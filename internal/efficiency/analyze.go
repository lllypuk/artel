package efficiency

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Analyze runs the unified offline efficiency analysis pipeline over loaded
// saved Artel reports and/or compact summary rows.
func Analyze(ds *Dataset) (*AnalysisReport, error) {
	if ds == nil || len(ds.Artifacts) == 0 {
		return nil, errors.New("dataset is empty")
	}

	report := &AnalysisReport{
		Title:           ds.Title,
		OfflineBoundary: "Только офлайн-анализ сохранённых отчётов и сводок: без подключения к демону, SQLite, сети, секретам, запусков моделей и revmux; без автоматических изменений конфигурации или планировщика.",
		Warnings:        []Warning{},
		Requests:        []RequestAnalysis{},
		Projects:        []ProjectScopeView{},
		AgentSlices:     []AgentSliceView{},
		Roles:           []RoleBreakdown{},
		Models:          []ModelBreakdown{},
		Stages:          []StageSummary{},
		Observations:    []string{},
		Hypotheses:      []string{},
		Recommendations: []Recommendation{},
	}
	if report.Title == "" {
		report.Title = "Аналитика эффективности агентов Artel (офлайн)"
	}

	state := newAnalysisState()
	state.ingest(ds)
	state.buildProjects(report)
	state.buildAgentSlices(report)
	state.buildRequests(report)
	state.buildAggregates(report)
	buildCompleteness(report)
	buildInsights(report)

	return report, nil
}

type requestBucket struct {
	key         string
	requestID   string
	label       string
	outcomeHint string
	reqReports  []LoadedArtifact
	cardReports []LoadedArtifact
	reviews     []RequestReview
	reviewPages []LoadedArtifact
	transitions []CardTransition
	summary     *LoadedArtifact
}

type analysisState struct {
	inputCount       int
	projectReports   []LoadedArtifact
	agentReports     []LoadedArtifact
	cardReportCount  int
	reviewRoundCount int
	transitionCount  int
	summaryRowCount  int

	buckets      map[string]*requestBucket
	bucketOrder  []string
	seenSummary  map[string]SummaryRequestInput
	primaryModel []AgentGroupStats
	roleAgents   map[string][]AgentGroupStats
	warnings     []Warning
	notDouble    []string
}

func newAnalysisState() *analysisState {
	return &analysisState{
		buckets:     make(map[string]*requestBucket),
		seenSummary: make(map[string]SummaryRequestInput),
		roleAgents:  make(map[string][]AgentGroupStats),
	}
}

func (s *analysisState) getBucket(key, requestID, label, outcomeHint string) *requestBucket {
	b, ok := s.buckets[key]
	if !ok {
		b = &requestBucket{
			key:       key,
			requestID: requestID,
		}
		s.buckets[key] = b
		s.bucketOrder = append(s.bucketOrder, key)
	}
	if b.label == "" && label != "" {
		b.label = label
	}
	if b.outcomeHint == "" && outcomeHint != "" {
		b.outcomeHint = outcomeHint
	}
	return b
}

func (s *analysisState) ingest(ds *Dataset) {
	s.inputCount = len(ds.Artifacts)
	s.notDouble = append(s.notDouble, ds.DedupNotes...)
	for i := range ds.Artifacts {
		art := ds.Artifacts[i]
		switch art.Kind {
		case "stats_project":
			s.projectReports = append(s.projectReports, art)
		case "stats_agents":
			s.agentReports = append(s.agentReports, art)
		case "stats_request":
			b := s.getBucket("req:"+art.Request.RequestID, art.Request.RequestID, art.Label, art.OutcomeHint)
			b.reqReports = append(b.reqReports, art)
		case "stats_task":
			s.cardReportCount++
			b := s.getBucket("req:"+art.Card.RequestID, art.Card.RequestID, art.Label, "")
			b.cardReports = append(b.cardReports, art)
		case "request_reviews", "request_review":
			s.reviewRoundCount += len(art.Reviews)
			for _, rev := range art.Reviews {
				b := s.getBucket("req:"+rev.RequestID, rev.RequestID, art.Label, "")
				b.reviews = append(b.reviews, rev)
				b.reviewPages = append(b.reviewPages, art)
			}
		case "card_transitions":
			s.transitionCount += len(art.Transitions)
			for _, tr := range art.Transitions {
				b := s.getBucket("req:"+tr.RequestID, tr.RequestID, art.Label, "")
				b.transitions = append(b.transitions, tr)
			}
		case "summary_row":
			s.ingestSummaryRow(art)
		}
	}
}

func (s *analysisState) ingestSummaryRow(art LoadedArtifact) {
	row := *art.Summary
	norm := strings.ToLower(strings.TrimSpace(row.Label))
	if prev, exists := s.seenSummary[norm]; exists {
		if equalSummaryRow(prev, row) {
			s.notDouble = append(s.notDouble, fmt.Sprintf("Повторная строка сводки «%s» пропущена без двойного учёта.", row.Label))
			s.warnings = append(s.warnings, Warning{
				Code:    "duplicate_summary_input",
				Scope:   row.Label,
				Message: fmt.Sprintf("Строка сводки «%s» встретилась повторно с теми же данными; дубликат пропущен без суммирования.", row.Label),
			})
		} else {
			s.warnings = append(s.warnings, Warning{
				Code:    "duplicate_summary_conflict",
				Scope:   row.Label,
				Message: fmt.Sprintf("Строка сводки «%s» встретилась повторно с отличающимися значениями; сохранена первая запись без суммирования.", row.Label),
			})
		}
		return
	}
	s.seenSummary[norm] = row
	s.summaryRowCount++
	key := fmt.Sprintf("sum:%03d:%s", s.summaryRowCount, row.Label)
	b := s.getBucket(key, "", row.Label, row.Outcome)
	copied := art
	b.summary = &copied
}

func equalSummaryRow(a, b SummaryRequestInput) bool {
	eqPtr := func(x, y *int64) bool {
		if x == nil && y == nil {
			return true
		}
		if x == nil || y == nil {
			return false
		}
		return *x == *y
	}
	return normalizeOutcome(a.Outcome) == normalizeOutcome(b.Outcome) &&
		a.RevmuxRounds == b.RevmuxRounds &&
		a.CardReturns == b.CardReturns &&
		a.Coordinator.ACPTurns == b.Coordinator.ACPTurns &&
		eqPtr(a.Coordinator.TotalTokens, b.Coordinator.TotalTokens) &&
		eqPtr(a.Coordinator.CachedReadTokens, b.Coordinator.CachedReadTokens) &&
		a.Developer.ACPTurns == b.Developer.ACPTurns &&
		eqPtr(a.Developer.TotalTokens, b.Developer.TotalTokens) &&
		eqPtr(a.Developer.CachedReadTokens, b.Developer.CachedReadTokens)
}

func (s *analysisState) buildProjects(report *AnalysisReport) {
	if len(s.projectReports) == 0 {
		return
	}
	byProject := make(map[string][]LoadedArtifact)
	var ids []string
	for _, art := range s.projectReports {
		pid := art.Project.ProjectID
		if _, ok := byProject[pid]; !ok {
			ids = append(ids, pid)
		}
		byProject[pid] = append(byProject[pid], art)
	}
	sort.Strings(ids)
	for _, pid := range ids {
		list := byProject[pid]
		if len(list) > 1 {
			sort.Slice(list, func(i, j int) bool {
				return list[i].Project.Window.AsOf < list[j].Project.Window.AsOf
			})
			s.warnings = append(s.warnings, Warning{
				Code:    "project_scope_overlap",
				Scope:   pid,
				Message: fmt.Sprintf("Передано %d отчётов stats project для проекта %s; для сводки проекта взят последний снимок (as_of=%s) без суммирования.", len(list), pid, list[len(list)-1].Project.Window.AsOf),
			})
		}
		p := list[len(list)-1].Project
		report.Projects = append(report.Projects, ProjectScopeView{
			ProjectID:   p.ProjectID,
			Archived:    p.Archived,
			Window:      p.Window,
			Flow:        p.Flow,
			Effort:      p.Effort,
			Waits:       p.Waits,
			Quality:     p.Quality,
			Autonomy:    p.Autonomy,
			Reliability: p.Reliability,
			Usage:       p.Usage,
			Derived:     computeDerived(p.Usage),
			ScopeNote:   "Проектная сводка показана отдельно и не суммируется с отчётами по отдельным запросам.",
		})
	}
	if len(s.buckets) > 0 {
		s.notDouble = append(s.notDouble, "Отчёты stats project не суммировались с отчётами stats request / сводками запросов.")
	}
}

func (s *analysisState) buildAgentSlices(report *AnalysisReport) {
	for _, art := range s.agentReports {
		a := art.Agents
		report.AgentSlices = append(report.AgentSlices, AgentSliceView{
			Source:    art.Source,
			Window:    a.Window,
			Totals:    a.Totals,
			Derived:   computeDerived(a.Totals.Usage),
			Groups:    a.Groups,
			ScopeNote: "Срез stats agents показан отдельно и не суммируется с отчётами stats request или stats project.",
		})
	}
	if len(s.agentReports) > 0 && (len(s.buckets) > 0 || len(s.projectReports) > 0) {
		s.notDouble = append(s.notDouble, "Срезы stats agents не суммировались с отчётами stats request / stats project.")
	}
}

func (s *analysisState) buildRequests(report *AnalysisReport) {
	for _, key := range s.bucketOrder {
		b := s.buckets[key]
		ra := s.analyzeBucket(b)
		report.Requests = append(report.Requests, ra)
	}
}

func (s *analysisState) analyzeBucket(b *requestBucket) RequestAnalysis {
	if b.summary != nil && len(b.reqReports) == 0 && len(b.cardReports) == 0 {
		return s.analyzeSummaryBucket(b)
	}
	if len(b.reqReports) == 0 && len(b.cardReports) > 0 {
		return s.analyzeCardOnlyBucket(b)
	}
	if len(b.reqReports) == 0 {
		return s.analyzeReviewsOnlyBucket(b)
	}
	return s.analyzeRequestReportsBucket(b)
}

func (s *analysisState) analyzeSummaryBucket(b *requestBucket) RequestAnalysis {
	row := b.summary.Summary
	coordUsage := emptyUsage(row.Coordinator.ACPTurns)
	coordUsage.TotalTokens = fullCounter(row.Coordinator.ACPTurns, row.Coordinator.TotalTokens)
	coordUsage.CachedReadTokens = unknownCoverageCounter(row.Coordinator.ACPTurns, row.Coordinator.CachedReadTokens)

	devUsage := emptyUsage(row.Developer.ACPTurns)
	devUsage.TotalTokens = fullCounter(row.Developer.ACPTurns, row.Developer.TotalTokens)
	devUsage.CachedReadTokens = unknownCoverageCounter(row.Developer.ACPTurns, row.Developer.CachedReadTokens)

	totalUsage := mergeUsage(coordUsage, devUsage)
	cardReturns := row.CardReturns

	ra := RequestAnalysis{
		Key:         b.key,
		Label:       row.Label,
		SourceKind:  "summary_aggregate",
		Outcome:     normalizeOutcome(row.Outcome),
		Usage:       totalUsage,
		Derived:     computeDerived(totalUsage),
		Coordinator: RoleSnapshot{Usage: coordUsage, Derived: computeDerived(coordUsage)},
		Developer:   RoleSnapshot{Usage: devUsage, Derived: computeDerived(devUsage)},
		CardReturns: &cardReturns,
		Cards:       []CardAnalysis{},
		Reviews: RequestReviewView{
			RoundsRecorded: row.RevmuxRounds,
			RoundsKnown:    true,
			RoundsComplete: true,
			DetailedRounds: []ReviewRoundSummary{},
		},
		ReworkAttribution: ReworkCostAttribution{
			MethodNote: "Сводка содержит только общие агрегаты по ролям без разбивки по карточкам, раундам revmux и периодам [from, to); точная доля расходов на исправления по этому вводу не выделяется.",
		},
		Note: row.Note,
	}
	ra.DevTokenShare = roleShareRatio(devUsage.TotalTokens, totalUsage.TotalTokens)
	return ra
}

func (s *analysisState) analyzeCardOnlyBucket(b *requestBucket) RequestAnalysis {
	label := b.label
	if label == "" {
		label = b.requestID
	}
	dedupCards := s.deduplicateCardReports(b.cardReports, b.requestID)
	usage := emptyUsage(0)
	var devEffort EffortMetric
	cards := make([]CardAnalysis, 0, len(dedupCards))
	totalReturns := 0
	for _, c := range dedupCards {
		usage = mergeUsage(usage, c.Usage)
		devEffort = mergeEffort(devEffort, c.DeveloperEffort)
		totalReturns += c.Quality.ReworkReturns
		cards = append(cards, CardAnalysis{
			CardID:                 c.CardID,
			State:                  c.Flow.State,
			LeadTimeMS:             c.Flow.LeadTimeMS,
			ReviewSubmissions:      c.Quality.ReviewSubmissions,
			ReviewReturns:          c.Quality.ReviewReturns,
			ReworkReturns:          c.Quality.ReworkReturns,
			FirstPassAccepted:      c.Quality.FirstPassAccepted,
			DeveloperEffort:        c.DeveloperEffort,
			Usage:                  c.Usage,
			Derived:                computeDerived(c.Usage),
			StageTime:              c.Flow.StageTime,
			QueueTimeInPeriod:      c.Flow.QueueTimeInPeriod,
			DependencyWaitInPeriod: c.Flow.DependencyWaitInPeriod,
		})
		s.primaryModel = append(s.primaryModel, c.Agents...)
	}
	revView := s.analyzeReviews(b.requestID, b.reviews, b.reviewPages)
	reworkAttr := s.computeReworkAttribution(b.requestID, cards, nil, revView)
	return RequestAnalysis{
		Key:               b.key,
		RequestID:         b.requestID,
		ProjectID:         dedupCards[0].ProjectID,
		Label:             label,
		SourceKind:        "stats_task_only",
		Outcome:           "неизвестно (только карточки)",
		Window:            &dedupCards[0].Window,
		Usage:             usage,
		Derived:           computeDerived(usage),
		Coordinator:       RoleSnapshot{Usage: emptyUsage(0), Derived: computeDerived(emptyUsage(0))},
		Developer:         RoleSnapshot{Usage: usage, Derived: computeDerived(usage), Effort: &devEffort},
		CardReturns:       &totalReturns,
		Cards:             cards,
		Reviews:           revView,
		ReworkAttribution: reworkAttr,
		TransitionCount:   len(b.transitions),
		ReturnTransitions: countReturnTransitions(b.transitions),
		Note:              "Входные данные содержат только отчёты stats task (усилия разработчика по карточкам); ходы координатора находятся на уровне запроса и здесь отсутствуют.",
	}
}

func (s *analysisState) analyzeReviewsOnlyBucket(b *requestBucket) RequestAnalysis {
	label := b.label
	if label == "" {
		label = b.requestID
	}
	revView := s.analyzeReviews(b.requestID, b.reviews, b.reviewPages)
	return RequestAnalysis{
		Key:         b.key,
		RequestID:   b.requestID,
		Label:       label,
		SourceKind:  "reviews_only",
		Outcome:     "неизвестно (только история ревью)",
		Usage:       emptyUsage(0),
		Derived:     computeDerived(emptyUsage(0)),
		Coordinator: RoleSnapshot{Usage: emptyUsage(0), Derived: computeDerived(emptyUsage(0))},
		Developer:   RoleSnapshot{Usage: emptyUsage(0), Derived: computeDerived(emptyUsage(0))},
		Cards:       []CardAnalysis{},
		Reviews:     revView,
		ReworkAttribution: ReworkCostAttribution{
			MethodNote: "Есть только история ревью без отчётов stats request; расход токенов и ходов ACP неизвестен.",
		},
		TransitionCount:   len(b.transitions),
		ReturnTransitions: countReturnTransitions(b.transitions),
	}
}

func (s *analysisState) analyzeRequestReportsBucket(b *requestBucket) RequestAnalysis {
	label := b.label
	if label == "" {
		label = b.requestID
	}
	primary, slices, subWindows := s.reconcileRequestWindows(b.requestID, b.reqReports)
	if len(b.cardReports) > 0 {
		s.notDouble = append(s.notDouble, fmt.Sprintf("Отчёты stats task для запроса %s не суммировались с stats request (карточки уже входят в stats request).", label))
	}

	var usage UsageMetrics
	var effort RoleEffortSummary
	var waits WaitMetric
	var quality QualityMetrics
	var reliability ReliabilityMetrics
	var agents []AgentGroupStats

	if len(slices) > 0 {
		usage = emptyUsage(0)
		for _, sl := range slices {
			usage = mergeUsage(usage, sl.Usage)
			effort = mergeRoleEffort(effort, sl.Effort)
			waits = mergeWaitSum(waits, sl.Waits)
			quality.ReviewSubmissions += sl.Quality.ReviewSubmissions
			quality.ReviewReturns += sl.Quality.ReviewReturns
			quality.ReworkReturns += sl.Quality.ReworkReturns
			reliability = mergeReliability(reliability, sl.Reliability)
			agents = append(agents, sl.Agents...)
		}
		quality.CompletedCards = primary.Quality.CompletedCards
		quality.ReviewedCompletedCards = primary.Quality.ReviewedCompletedCards
		quality.UnreviewedCompletedCards = primary.Quality.UnreviewedCompletedCards
		quality.FirstPassAcceptedCards = primary.Quality.FirstPassAcceptedCards
		quality.FirstPassAcceptanceRate = primary.Quality.FirstPassAcceptanceRate
		quality.CompletedReviewIterations = primary.Quality.CompletedReviewIterations
		quality.AvgIterationsPerReviewedCard = primary.Quality.AvgIterationsPerReviewedCard
	} else {
		usage = primary.Usage
		effort = primary.Effort
		waits = primary.Waits
		quality = primary.Quality
		reliability = primary.Reliability
		agents = primary.Agents
	}

	s.primaryModel = append(s.primaryModel, agents...)
	coordUsage, devUsage := splitUsageByRole(agents, usage)
	coordEff := effort.Coordinator
	devEff := effort.Developer

	cards := make([]CardAnalysis, 0, len(primary.Cards))
	for _, c := range primary.Cards {
		cards = append(cards, CardAnalysis{
			CardID:                 c.CardID,
			State:                  c.State,
			LeadTimeMS:             c.LeadTimeMS,
			ReviewSubmissions:      c.Quality.ReviewSubmissions,
			ReviewReturns:          c.Quality.ReviewReturns,
			ReworkReturns:          c.Quality.ReworkReturns,
			FirstPassAccepted:      c.Quality.FirstPassAccepted,
			DeveloperEffort:        c.DeveloperEffort,
			Usage:                  c.Usage,
			Derived:                computeDerived(c.Usage),
			StageTime:              c.StageTime,
			QueueTimeInPeriod:      c.QueueTimeInPeriod,
			DependencyWaitInPeriod: c.DependencyWaitInPeriod,
		})
	}

	revView := s.analyzeReviews(b.requestID, b.reviews, b.reviewPages)
	periodViews := buildPeriodSliceViews(slices, subWindows)
	reworkAttr := s.computeReworkAttribution(b.requestID, cards, periodViews, revView)

	returns := quality.ReworkReturns
	outcome := deriveRequestOutcome(primary, b.outcomeHint, revView)
	winCopy := primary.Window

	ra := RequestAnalysis{
		Key:               b.key,
		RequestID:         primary.RequestID,
		ProjectID:         primary.ProjectID,
		Label:             label,
		SourceKind:        "stats_request",
		Outcome:           outcome,
		Window:            &winCopy,
		PeriodSlices:      periodViews,
		LeadTimeMS:        primary.Flow.LeadTimeMS,
		OpenElapsedMS:     primary.Flow.OpenElapsedMS,
		Usage:             usage,
		Derived:           computeDerived(usage),
		Coordinator:       RoleSnapshot{Usage: coordUsage, Derived: computeDerived(coordUsage), Effort: &coordEff},
		Developer:         RoleSnapshot{Usage: devUsage, Derived: computeDerived(devUsage), Effort: &devEff},
		Effort:            &effort,
		Waits:             &waits,
		Quality:           &quality,
		Autonomy:          &primary.Autonomy,
		Reliability:       &reliability,
		CardReturns:       &returns,
		Cards:             cards,
		Reviews:           revView,
		ReworkAttribution: reworkAttr,
		TransitionCount:   len(b.transitions),
		ReturnTransitions: countReturnTransitions(b.transitions),
	}
	ra.DevTokenShare = roleShareRatio(devUsage.TotalTokens, usage.TotalTokens)
	return ra
}

// reconcileRequestWindows resolves multiple RequestMetricsReports for one request:
//   - 1 report -> returns it directly.
//   - 1 full-lifetime report + bounded [from, to) sub-window(s) -> uses full-lifetime
//     as primary and keeps bounded slices strictly for rework attribution without summing.
//   - All pairwise non-overlapping [from, to) slices -> returns all slices for additive
//     summation plus latest slice for snapshot context.
//   - Overlapping/duplicate snapshots -> emits scope_overlap warning and picks latest as_of.
func (s *analysisState) reconcileRequestWindows(requestID string, arts []LoadedArtifact) (*RequestMetricsReport, []*RequestMetricsReport, []*RequestMetricsReport) {
	if len(arts) == 1 {
		return arts[0].Request, nil, nil
	}
	var fullLifetime []*RequestMetricsReport
	var bounded []*RequestMetricsReport
	for _, a := range arts {
		if a.Request.Window.From == nil && a.Request.Window.To == nil {
			fullLifetime = append(fullLifetime, a.Request)
		} else {
			bounded = append(bounded, a.Request)
		}
	}
	sortByAsOf := func(list []*RequestMetricsReport) {
		sort.Slice(list, func(i, j int) bool {
			return list[i].Window.AsOf < list[j].Window.AsOf
		})
	}
	sortByWindowStart := func(list []*RequestMetricsReport) {
		sort.Slice(list, func(i, j int) bool {
			pi := parseWindow(list[i].Window)
			pj := parseWindow(list[j].Window)
			if pi.hasFrom && pj.hasFrom && !pi.from.Equal(pj.from) {
				return pi.from.Before(pj.from)
			}
			return list[i].Window.AsOf < list[j].Window.AsOf
		})
	}

	if len(fullLifetime) > 0 {
		sortByAsOf(fullLifetime)
		if len(fullLifetime) > 1 {
			s.warnings = append(s.warnings, Warning{
				Code:    "scope_overlap",
				Scope:   requestID,
				Message: fmt.Sprintf("Найдено %d полных снимков stats request для запроса %s; взят последний (as_of=%s), дубликаты не суммировались.", len(fullLifetime), requestID, fullLifetime[len(fullLifetime)-1].Window.AsOf),
			})
		}
		if len(bounded) > 0 {
			bounded = s.deduplicateBoundedSubWindows(requestID, bounded)
			sortByWindowStart(bounded)
			if hasPairwiseReportWindowOverlap(bounded) {
				s.warnings = append(s.warnings, Warning{
					Code:    "scope_overlap",
					Scope:   requestID,
					Message: fmt.Sprintf("Частично пересекающиеся подокна [from, to) для запроса %s (%d шт.) не будут суммироваться при оценке окна после ревью.", requestID, len(bounded)),
				})
			}
			s.notDouble = append(s.notDouble, fmt.Sprintf("Оконные срезы [from, to) для запроса %s (%d шт.) использованы только для атрибуции периодов и не суммировались с полным отчётом запроса.", requestID, len(bounded)))
		}
		return fullLifetime[len(fullLifetime)-1], nil, bounded
	}

	bounded = s.deduplicateBoundedSubWindows(requestID, bounded)
	sortByWindowStart(bounded)
	if !hasPairwiseReportWindowOverlap(bounded) {
		return bounded[len(bounded)-1], bounded, nil
	}
	sortByAsOf(bounded)
	s.warnings = append(s.warnings, Warning{
		Code:    "scope_overlap",
		Scope:   requestID,
		Message: fmt.Sprintf("Пересекающиеся окна stats request для запроса %s (%d отчётов); для итогов взят последний снимок (as_of=%s) без двойного счёта.", requestID, len(bounded), bounded[len(bounded)-1].Window.AsOf),
	})
	return bounded[len(bounded)-1], nil, nil
}

func (s *analysisState) deduplicateBoundedSubWindows(requestID string, list []*RequestMetricsReport) []*RequestMetricsReport {
	if len(list) <= 1 {
		return list
	}
	var unique []*RequestMetricsReport
	dups := 0
	for _, item := range list {
		matched := false
		for i, prev := range unique {
			if sameWindowBounds(prev.Window, item.Window) {
				if item.Window.AsOf > prev.Window.AsOf {
					unique[i] = item
				}
				dups++
				matched = true
				break
			}
		}
		if !matched {
			unique = append(unique, item)
		}
	}
	if dups > 0 {
		s.warnings = append(s.warnings, Warning{
			Code:    "scope_overlap",
			Scope:   requestID,
			Message: fmt.Sprintf("Повторяющиеся подокна с одинаковыми границами [from, to) для запроса %s (%d дубл.) дедуплицированы без двойного счёта.", requestID, dups),
		})
	}
	return unique
}

func hasPairwiseReportWindowOverlap(list []*RequestMetricsReport) bool {
	for i := 0; i < len(list); i++ {
		for j := i + 1; j < len(list); j++ {
			if windowsOverlap(list[i].Window, list[j].Window) {
				return true
			}
		}
	}
	return false
}

func hasPairwiseSliceWindowOverlap(list []PeriodSliceView) bool {
	for i := 0; i < len(list); i++ {
		for j := i + 1; j < len(list); j++ {
			if windowsOverlap(list[i].Window, list[j].Window) {
				return true
			}
		}
	}
	return false
}

func (s *analysisState) deduplicateCardReports(arts []LoadedArtifact, requestID string) []*CardMetricsReport {
	byCard := make(map[string][]*CardMetricsReport)
	var ids []string
	for _, a := range arts {
		cid := a.Card.CardID
		if _, ok := byCard[cid]; !ok {
			ids = append(ids, cid)
		}
		byCard[cid] = append(byCard[cid], a.Card)
	}
	sort.Strings(ids)
	out := make([]*CardMetricsReport, 0, len(ids))
	for _, cid := range ids {
		list := byCard[cid]
		sort.Slice(list, func(i, j int) bool {
			return list[i].Window.AsOf < list[j].Window.AsOf
		})
		if len(list) > 1 {
			s.warnings = append(s.warnings, Warning{
				Code:    "scope_overlap",
				Scope:   requestID + "/" + cid,
				Message: fmt.Sprintf("Найдено %d отчётов stats task для карточки %s; взят последний снимок без суммирования.", len(list), cid),
			})
		}
		out = append(out, list[len(list)-1])
	}
	return out
}

func deduplicateSortedReviews(raw []RequestReview) []RequestReview {
	byID := make(map[string]RequestReview, len(raw))
	for _, rev := range raw {
		byID[rev.ID] = rev
	}
	dedup := make([]RequestReview, 0, len(byID))
	for _, rev := range byID {
		dedup = append(dedup, rev)
	}
	sort.Slice(dedup, func(i, j int) bool {
		if dedup[i].Round != dedup[j].Round {
			return dedup[i].Round < dedup[j].Round
		}
		if dedup[i].CreatedAt != dedup[j].CreatedAt {
			return dedup[i].CreatedAt < dedup[j].CreatedAt
		}
		return dedup[i].ID < dedup[j].ID
	})
	return dedup
}

func (s *analysisState) analyzeReviews(requestID string, raw []RequestReview, pages []LoadedArtifact) RequestReviewView {
	view := RequestReviewView{
		DetailedRounds: []ReviewRoundSummary{},
	}
	if len(raw) == 0 {
		return view
	}
	dedup := deduplicateSortedReviews(raw)
	view.RoundsRecorded = len(dedup)
	view.RoundsKnown = true
	seenRounds := make(map[int]bool, len(dedup))
	maxRound := 0
	var execSum, wallSum int64

	for _, rev := range dedup {
		seenRounds[rev.Round] = true
		if rev.Round > maxRound {
			maxRound = rev.Round
		}
		rs := summarizeReviewRound(rev)
		view.DetailedRounds = append(view.DetailedRounds, rs)
		view.TotalGatingFindings += rev.GatingCount
		if rev.RetryOf != "" {
			view.RetryRounds++
		}
		tallyReviewState(&view, rev.State)
		if rs.ExecDurationMS != nil {
			view.KnownExecDurationCnt++
			execSum += *rs.ExecDurationMS
		}
		if rs.TotalDurationMS != nil {
			view.KnownWallDurationCnt++
			wallSum += *rs.TotalDurationMS
		}
	}
	if view.KnownExecDurationCnt > 0 {
		view.TotalExecDurationMS = &execSum
	}
	if view.KnownWallDurationCnt > 0 {
		view.TotalWallDurationMS = &wallSum
	}
	s.checkReviewCompleteness(requestID, &view, seenRounds, maxRound, pages)
	return view
}

func tallyReviewState(view *RequestReviewView, state string) {
	switch state {
	case "passed":
		view.PassedRounds++
	case "failed":
		view.FailedRounds++
	case "degraded":
		view.DegradedRounds++
	case "error", "interrupted":
		view.ErrorOrInterrupted++
	}
}

func (s *analysisState) checkReviewCompleteness(requestID string, view *RequestReviewView, seenRounds map[int]bool, maxRound int, pages []LoadedArtifact) {
	for r := 1; r <= maxRound; r++ {
		if !seenRounds[r] {
			view.MissingRoundNumbers = append(view.MissingRoundNumbers, r)
		}
	}
	if len(view.MissingRoundNumbers) > 0 {
		s.warnings = append(s.warnings, Warning{
			Code:    "missing_review_rounds",
			Scope:   requestID,
			Message: fmt.Sprintf("В истории ревью запроса %s отсутствуют номера раундов %v (возможна неполная выгрузка страниц).", requestID, view.MissingRoundNumbers),
		})
	}
	if hasUnclosedPagination(pages) {
		view.PaginationIncomplete = true
		s.warnings = append(s.warnings, Warning{
			Code:    "incomplete_review_pagination",
			Scope:   requestID,
			Message: fmt.Sprintf("Выгрузка requests reviews для запроса %s содержит next_after > 0 без завершающей страницы (next_after=0); число наблюдаемых раундов неполно.", requestID),
		})
	}
	view.RoundsComplete = !view.PaginationIncomplete && len(view.MissingRoundNumbers) == 0
}

func hasUnclosedPagination(pages []LoadedArtifact) bool {
	hasNonZero := false
	hasZeroPage := false
	for _, p := range pages {
		if p.Kind != "request_reviews" {
			continue
		}
		if p.NextAfter > 0 {
			hasNonZero = true
		} else {
			hasZeroPage = true
		}
	}
	return hasNonZero && !hasZeroPage
}

func summarizeReviewRound(rev RequestReview) ReviewRoundSummary {
	sev := make(map[string]int)
	for _, f := range rev.Findings {
		name := strings.ToLower(strings.TrimSpace(f.Severity))
		if name == "" {
			name = "unknown"
		}
		sev[name]++
	}
	var degraded []string
	if rev.Sources != nil && len(rev.Sources.Degraded) > 0 {
		degraded = append([]string(nil), rev.Sources.Degraded...)
	}
	return ReviewRoundSummary{
		ID:              rev.ID,
		Round:           rev.Round,
		Cycle:           rev.Cycle,
		Profile:         rev.Profile,
		State:           rev.State,
		GatePassed:      rev.GatePassed,
		GatingCount:     rev.GatingCount,
		FindingsCount:   len(rev.Findings),
		SeverityCounts:  sev,
		DegradedSources: degraded,
		RetryOf:         rev.RetryOf,
		StopReason:      rev.StopReason,
		QueueWaitMS:     parseTimestampPairMS(rev.CreatedAt, rev.StartedAt),
		ExecDurationMS:  parseTimestampPairMS(rev.StartedAt, rev.FinishedAt),
		TotalDurationMS: parseTimestampPairMS(rev.CreatedAt, rev.FinishedAt),
		CreatedAt:       rev.CreatedAt,
		StartedAt:       rev.StartedAt,
		FinishedAt:      rev.FinishedAt,
	}
}

func buildPeriodSliceViews(disjoint, subWindows []*RequestMetricsReport) []PeriodSliceView {
	src := disjoint
	if len(src) == 0 {
		src = subWindows
	}
	if len(src) == 0 {
		return nil
	}
	out := make([]PeriodSliceView, 0, len(src))
	for _, r := range src {
		out = append(out, PeriodSliceView{
			Window:      r.Window,
			Usage:       r.Usage,
			Derived:     computeDerived(r.Usage),
			Effort:      r.Effort,
			Quality:     r.Quality,
			Reliability: r.Reliability,
		})
	}
	return out
}

func findRoundOne(rounds []ReviewRoundSummary) (*ReviewRoundSummary, bool) {
	for i := range rounds {
		if rounds[i].Round == 1 {
			return &rounds[i], true
		}
	}
	return nil, false
}

func (s *analysisState) computeReworkAttribution(requestID string, cards []CardAnalysis, slices []PeriodSliceView, revView RequestReviewView) ReworkCostAttribution {
	attr := ReworkCostAttribution{}
	tallyReworkCards(&attr, cards)

	if len(slices) > 0 && len(revView.DetailedRounds) > 0 {
		s.attributePostRoundOneWindow(requestID, &attr, slices, revView)
		if attr.MethodNote != "" {
			return attr
		}
	}
	if attr.ReworkedCardCount > 0 {
		attr.MethodNote = "Карточки с возвратами включают и первичную разработку, и исправления; без оконного среза [from, to) от завершения раунда 1 это верхняя оценка расходов разработчика, а не чистая стоимость доработок."
	} else {
		attr.MethodNote = "Оконный срез периода после раунда 1 revmux отсутствует; возвраты карточек и раунды revmux сопоставляются на уровне запроса."
	}
	return attr
}

func tallyReworkCards(attr *ReworkCostAttribution, cards []CardAnalysis) {
	if len(cards) == 0 {
		return
	}
	reworked := emptyUsage(0)
	firstPass := emptyUsage(0)
	for _, c := range cards {
		if c.ReworkReturns > 0 || c.ReviewReturns > 0 {
			attr.ReworkedCardCount++
			reworked = mergeUsage(reworked, c.Usage)
		} else {
			attr.FirstPassCardCount++
			firstPass = mergeUsage(firstPass, c.Usage)
		}
	}
	if attr.ReworkedCardCount > 0 {
		attr.ReworkedCardsDevUsage = &reworked
	}
	if attr.FirstPassCardCount > 0 {
		attr.FirstPassCardsDevUsage = &firstPass
	}
}

func (s *analysisState) attributePostRoundOneWindow(requestID string, attr *ReworkCostAttribution, slices []PeriodSliceView, revView RequestReviewView) {
	r1, ok := findRoundOne(revView.DetailedRounds)
	if !ok {
		attr.MethodNote = "В загруженной истории ревью отсутствует раунд 1 (round=1); оконные срезы после более поздних раундов не трактуются как оценка расхода после первого ревью."
		return
	}
	if r1.State == "passed" {
		attr.MethodNote = "Раунд 1 revmux завершился со статусом passed; последующие оконные срезы не относятся к исправлениям после отказа ревью."
		return
	}
	if r1.FinishedAt == "" {
		attr.MethodNote = fmt.Sprintf("У раунда 1 revmux (state=%s) отсутствует finished_at; граница начала окна после раунда 1 не определена.", r1.State)
		return
	}
	r1End, err := time.Parse(time.RFC3339Nano, r1.FinishedAt)
	if err != nil {
		attr.MethodNote = "Некорректный формат finished_at у раунда 1 revmux; граница окна после раунда 1 не определена."
		return
	}
	var matched []PeriodSliceView
	for _, sl := range slices {
		pw := parseWindow(sl.Window)
		if pw.valid && pw.hasFrom && !pw.from.Before(r1End.UTC()) {
			matched = append(matched, sl)
		}
	}
	if len(matched) == 0 {
		return
	}
	if hasPairwiseSliceWindowOverlap(matched) {
		attr.MethodNote = "Оконные срезы после раунда 1 revmux частично пересекаются и не суммированы во избежание двойного счёта (см. предупреждение scope_overlap)."
		return
	}
	reworkSlice := emptyUsage(0)
	for _, sl := range matched {
		reworkSlice = mergeUsage(reworkSlice, sl.Usage)
	}
	attr.ReworkWindowSliceUsage = &reworkSlice
	if r1.State == "failed" {
		attr.MethodNote = fmt.Sprintf("Оценка расхода в непересекающемся окне после завершения раунда 1 revmux (state=failed, from >= %s): включает ходы после возврата, но может также включать координацию, проверку, закрытие и иные ходы запроса; не суммируется повторно с полным итогом.", r1.FinishedAt)
		return
	}
	_ = requestID
	attr.MethodNote = fmt.Sprintf("Оценка расхода в непересекающемся окне после раунда 1 revmux (state=%s, from >= %s): может включать повтор ревью и восстановление, а не только исправления кода; не суммируется повторно с полным итогом.", r1.State, r1.FinishedAt)
}

func splitUsageByRole(agents []AgentGroupStats, fallbackTotal UsageMetrics) (UsageMetrics, UsageMetrics) {
	coord := emptyUsage(0)
	dev := emptyUsage(0)
	for _, g := range agents {
		switch g.Key.Role {
		case "coordinator":
			coord = mergeUsage(coord, g.Usage)
		case "developer":
			dev = mergeUsage(dev, g.Usage)
		}
	}
	if len(agents) == 0 && fallbackTotal.ACPTurns == 0 {
		return coord, dev
	}
	return coord, dev
}

func countReturnTransitions(transitions []CardTransition) int {
	n := 0
	for _, tr := range transitions {
		if tr.To == "development" && (tr.From == "review" || tr.From == "testing" || tr.From == "pull_request" || tr.From == "release" || tr.From == "done") {
			n++
		}
	}
	return n
}

func normalizeOutcome(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "закрыт", "closed", "done":
		return "закрыт"
	case "блокировка", "blocked":
		return "блокировка"
	case "in_progress", "в работе":
		return "в работе"
	case "todo", "ожидание":
		return "todo"
	default:
		return strings.TrimSpace(raw)
	}
}

func deriveRequestOutcome(rep *RequestMetricsReport, hint string, rev RequestReviewView) string {
	if hint != "" {
		return normalizeOutcome(hint)
	}
	if rep.Flow.State == "done" {
		return "закрыт"
	}
	if rep.Reliability.BlockedTurns > 0 || rev.ErrorOrInterrupted > 0 || rev.DegradedRounds > 0 || (rev.FailedRounds > 0 && rev.PassedRounds == 0) {
		return "блокировка"
	}
	return normalizeOutcome(rep.Flow.State)
}

func roleShareRatio(part, total UsageCounter) *float64 {
	if !hasCompleteCounter(part) || !hasCompleteCounter(total) || *total.Total <= 0 {
		return nil
	}
	r := float64(*part.Total) / float64(*total.Total)
	return &r
}

func (s *analysisState) buildAggregates(report *AnalysisReport) {
	report.Warnings = append(report.Warnings, s.warnings...)
	report.Scope = ScopeSummary{
		InputCount:           s.inputCount,
		RequestCount:         len(report.Requests),
		ProjectReportCount:   len(s.projectReports),
		CardReportCount:      s.cardReportCount,
		AgentReportCount:     len(s.agentReports),
		ReviewRoundCount:     s.reviewRoundCount,
		TransitionCount:      s.transitionCount,
		SummaryRowCount:      s.summaryRowCount,
		MixedWindows:         detectMixedWindows(report.Requests),
		ScopesNotDoubleCount: s.notDouble,
	}
	if report.Scope.MixedWindows {
		report.Warnings = append(report.Warnings, Warning{
			Code:    "mixed_windows",
			Scope:   "requests",
			Message: "Запросы в выборке имеют разные отчётные окна [from, to) (например, полный срок vs ограниченный период); сравнение между ними требует учёта границ периода.",
		})
	}

	s.aggregateRequestsAndRoles(report)
	s.aggregateModels(report)
	s.aggregateStages(report)
	s.aggregateCohortComparison(report)
}

func detectMixedWindows(requests []RequestAnalysis) bool {
	var first *MetricsWindow
	for i := range requests {
		if requests[i].Window == nil {
			continue
		}
		if first == nil {
			first = requests[i].Window
			continue
		}
		if !sameWindowBounds(*first, *requests[i].Window) {
			return true
		}
	}
	return false
}

func accumulateRequestReviewTotals(r RequestAnalysis, tot *AggregateTotals, revAgg *AggregateReviewView, execSum, wallSum *int64) {
	if r.Reviews.RoundsKnown {
		tot.RevmuxRounds += r.Reviews.RoundsRecorded
		tot.RevmuxRoundsKnown++
		revAgg.TotalRounds += r.Reviews.RoundsRecorded
		revAgg.RequestsWithRoundCount++
		if !r.Reviews.RoundsComplete {
			revAgg.IncompleteRequests++
		}
	}
	if len(r.Reviews.DetailedRounds) == 0 {
		return
	}
	revAgg.RequestsWithDetail++
	revAgg.PassedRounds += r.Reviews.PassedRounds
	revAgg.FailedRounds += r.Reviews.FailedRounds
	revAgg.DegradedRounds += r.Reviews.DegradedRounds
	revAgg.ErrorOrInterrupted += r.Reviews.ErrorOrInterrupted
	revAgg.RetryRounds += r.Reviews.RetryRounds
	revAgg.TotalGatingFindings += r.Reviews.TotalGatingFindings
	revAgg.KnownExecDurationCnt += r.Reviews.KnownExecDurationCnt
	revAgg.KnownWallDurationCnt += r.Reviews.KnownWallDurationCnt
	if r.Reviews.TotalExecDurationMS != nil {
		*execSum += *r.Reviews.TotalExecDurationMS
	}
	if r.Reviews.TotalWallDurationMS != nil {
		*wallSum += *r.Reviews.TotalWallDurationMS
	}
}

func (s *analysisState) aggregateRequestsAndRoles(report *AnalysisReport) {
	tot := AggregateTotals{
		Requests:         len(report.Requests),
		Usage:            emptyUsage(0),
		RevmuxTokensNote: revmuxExclusionNote,
	}
	revAgg := AggregateReviewView{
		RevmuxTokensNote: revmuxExclusionNote,
	}
	coordUsage := emptyUsage(0)
	devUsage := emptyUsage(0)
	var aggEffort RoleEffortSummary
	var aggWaits WaitMetric
	var aggRel ReliabilityMetrics
	hasEffort, hasWaits, hasRel := false, false, false
	var execSum, wallSum int64

	for _, r := range report.Requests {
		switch r.Outcome {
		case "закрыт":
			tot.ClosedRequests++
		case "блокировка":
			tot.BlockedRequests++
		default:
			tot.OtherRequests++
		}
		accumulateRequestReviewTotals(r, &tot, &revAgg, &execSum, &wallSum)
		if r.CardReturns != nil {
			tot.CardReturns += *r.CardReturns
			tot.CardReturnsKnown++
		}
		tot.Usage = mergeUsage(tot.Usage, r.Usage)
		coordUsage = mergeUsage(coordUsage, r.Coordinator.Usage)
		devUsage = mergeUsage(devUsage, r.Developer.Usage)
		if r.Effort != nil {
			aggEffort = mergeRoleEffort(aggEffort, *r.Effort)
			hasEffort = true
		}
		if r.Waits != nil {
			aggWaits = mergeWaitSum(aggWaits, *r.Waits)
			hasWaits = true
		}
		if r.Reliability != nil {
			aggRel = mergeReliability(aggRel, *r.Reliability)
			hasRel = true
		}
	}

	// If no request-level inputs exist, fall back to ProjectScopeView or AgentSliceView
	// so standalone `stats project` or `stats agents` reports still produce complete analysis.
	if len(report.Requests) == 0 {
		s.populateFallbackTotals(report, &tot, &coordUsage, &devUsage, &aggEffort, &aggWaits, &aggRel, &hasEffort, &hasWaits, &hasRel)
	}

	if revAgg.RequestsWithRoundCount > 0 && revAgg.IncompleteRequests == 0 {
		revAgg.RoundsComplete = true
		tot.RevmuxRoundsComplete = true
	}
	if revAgg.KnownExecDurationCnt > 0 {
		revAgg.TotalExecDurationMS = &execSum
	}
	if revAgg.KnownWallDurationCnt > 0 {
		revAgg.TotalWallDurationMS = &wallSum
	}
	tot.Derived = computeDerived(tot.Usage)
	if hasEffort {
		tot.Effort = &aggEffort
	}
	if hasWaits {
		tot.Waits = &aggWaits
	}
	if hasRel {
		tot.Reliability = &aggRel
	}
	report.Totals = tot
	report.ReviewSummary = revAgg

	coordRel, devRel := splitReliabilityByRole(s.primaryModel)
	var coordEffPtr, devEffPtr *EffortMetric
	if hasEffort {
		ce := aggEffort.Coordinator
		de := aggEffort.Developer
		coordEffPtr = &ce
		devEffPtr = &de
	}
	report.Roles = []RoleBreakdown{
		buildRoleBreakdown("coordinator", coordUsage, tot.Usage, coordEffPtr, coordRel),
		buildRoleBreakdown("developer", devUsage, tot.Usage, devEffPtr, devRel),
	}
}

func (s *analysisState) populateFallbackTotals(
	report *AnalysisReport,
	tot *AggregateTotals,
	coordUsage, devUsage *UsageMetrics,
	aggEffort *RoleEffortSummary,
	aggWaits *WaitMetric,
	aggRel *ReliabilityMetrics,
	hasEffort, hasWaits, hasRel *bool,
) {
	if len(report.Projects) > 0 {
		for _, p := range report.Projects {
			tot.Usage = mergeUsage(tot.Usage, p.Usage)
			*aggEffort = mergeRoleEffort(*aggEffort, p.Effort)
			*aggWaits = mergeWaitSum(*aggWaits, p.Waits.WallClock)
			*aggRel = mergeReliability(*aggRel, p.Reliability)
			*hasEffort, *hasWaits, *hasRel = true, true, true
		}
		for _, art := range s.projectReports {
			cu, du := splitUsageByRole(art.Project.Agents, art.Project.Usage)
			*coordUsage = mergeUsage(*coordUsage, cu)
			*devUsage = mergeUsage(*devUsage, du)
			s.primaryModel = append(s.primaryModel, art.Project.Agents...)
		}
		return
	}
	for _, a := range report.AgentSlices {
		tot.Usage = mergeUsage(tot.Usage, a.Totals.Usage)
		*aggRel = mergeReliability(*aggRel, a.Totals.Reliability)
		*hasRel = true
		cu, du := splitUsageByRole(a.Groups, a.Totals.Usage)
		*coordUsage = mergeUsage(*coordUsage, cu)
		*devUsage = mergeUsage(*devUsage, du)
		s.primaryModel = append(s.primaryModel, a.Groups...)
	}
}

func splitReliabilityByRole(agents []AgentGroupStats) (*ReliabilityMetrics, *ReliabilityMetrics) {
	if len(agents) == 0 {
		return nil, nil
	}
	var c, d ReliabilityMetrics
	hasC, hasD := false, false
	for _, g := range agents {
		switch g.Key.Role {
		case "coordinator":
			c = mergeReliability(c, g.Reliability)
			hasC = true
		case "developer":
			d = mergeReliability(d, g.Reliability)
			hasD = true
		}
	}
	var cp, dp *ReliabilityMetrics
	if hasC {
		cp = &c
	}
	if hasD {
		dp = &d
	}
	return cp, dp
}

func buildRoleBreakdown(role string, roleUsage, totalUsage UsageMetrics, eff *EffortMetric, rel *ReliabilityMetrics) RoleBreakdown {
	var turnShare *float64
	if totalUsage.ACPTurns > 0 {
		v := float64(roleUsage.ACPTurns) / float64(totalUsage.ACPTurns)
		turnShare = &v
	}
	return RoleBreakdown{
		Role:             role,
		TurnShare:        turnShare,
		TotalTokensShare: roleShareRatio(roleUsage.TotalTokens, totalUsage.TotalTokens),
		Usage:            roleUsage,
		Derived:          computeDerived(roleUsage),
		Effort:           eff,
		Reliability:      rel,
	}
}

func derefOrUnknown(p *string) string {
	if p == nil || strings.TrimSpace(*p) == "" {
		return "unknown"
	}
	return *p
}

func formatLevel(id, val *string) string {
	if id == nil && val == nil {
		return "default"
	}
	if id != nil && val != nil {
		return *id + "=" + *val
	}
	if val != nil {
		return *val
	}
	return *id
}

func (s *analysisState) aggregateModels(report *AnalysisReport) {
	if len(s.primaryModel) == 0 {
		report.ModelsNote = "В переданных данных нет группировки по моделям, адаптерам и профилям (раздел agents отсутствует)."
		return
	}
	type modelKey struct {
		role, adapter, profile, model, level string
	}
	agg := make(map[modelKey]*ModelBreakdown)
	keys := make([]modelKey, 0)
	modelRoles := make(map[string]map[string]bool)

	for _, g := range s.primaryModel {
		k := modelKey{
			role:    g.Key.Role,
			adapter: derefOrUnknown(g.Key.Adapter),
			profile: derefOrUnknown(g.Key.ProfileKey),
			model:   derefOrUnknown(g.Key.ConfiguredModel),
			level:   formatLevel(g.Key.ConfiguredLevelID, g.Key.ConfiguredLevelValue),
		}
		item, ok := agg[k]
		if !ok {
			item = &ModelBreakdown{
				Role:            k.role,
				Adapter:         k.adapter,
				ProfileKey:      k.profile,
				ConfiguredModel: k.model,
				ConfiguredLevel: k.level,
				Usage:           emptyUsage(0),
			}
			agg[k] = item
			keys = append(keys, k)
		}
		item.Usage = mergeUsage(item.Usage, g.Usage)
		item.Effort = mergeEffort(item.Effort, g.Effort)
		item.Reliability = mergeReliability(item.Reliability, g.Reliability)

		if k.model != "unknown" {
			if modelRoles[k.model] == nil {
				modelRoles[k.model] = make(map[string]bool)
			}
			modelRoles[k.model][k.role] = true
		}
	}

	sort.Slice(keys, func(i, j int) bool {
		if keys[i].role != keys[j].role {
			return keys[i].role < keys[j].role
		}
		if keys[i].model != keys[j].model {
			return keys[i].model < keys[j].model
		}
		if keys[i].adapter != keys[j].adapter {
			return keys[i].adapter < keys[j].adapter
		}
		return keys[i].profile < keys[j].profile
	})

	for _, k := range keys {
		item := agg[k]
		item.Derived = computeDerived(item.Usage)
		report.Models = append(report.Models, *item)
	}

	distinctModels := len(modelRoles)
	allSingleRole := distinctModels >= 2
	for _, roles := range modelRoles {
		if len(roles) > 1 {
			allSingleRole = false
			break
		}
	}
	if allSingleRole {
		report.ModelsConfounded = true
		report.ModelsNote = "Внимание: разные модели использовались строго в разных ролях (роль и модель полностью смешаны). Сравнение моделей с разными ролями не доказывает превосходство одной модели над другой."
	} else {
		report.ModelsNote = "Сравнение моделей корректно только внутри сопоставимых ролей и сопоставимого объёма задач."
	}
}

func (s *analysisState) aggregateStages(report *AnalysisReport) {
	totals := make(map[string]StageTimeMetric, len(canonicalStages))
	var queueAgg, depAgg StageTimeMetric
	hasAny := false

	addStages := func(stageMap map[string]StageTimeMetric, q, dep StageTimeMetric) {
		if len(stageMap) == 0 {
			return
		}
		hasAny = true
		for _, st := range canonicalStages {
			if m, ok := stageMap[st]; ok {
				totals[st] = mergeStageMetric(totals[st], m)
			}
		}
		queueAgg = mergeStageMetric(queueAgg, q)
		depAgg = mergeStageMetric(depAgg, dep)
	}

	for _, r := range report.Requests {
		for _, c := range r.Cards {
			addStages(c.StageTime, c.QueueTimeInPeriod, c.DependencyWaitInPeriod)
		}
	}
	if !hasAny && len(report.Projects) > 0 {
		for _, p := range report.Projects {
			if len(p.Flow.CardStageTime) > 0 {
				hasAny = true
				for _, st := range canonicalStages {
					if m, ok := p.Flow.CardStageTime[st]; ok {
						totals[st] = mergeStageMetric(totals[st], m)
					}
				}
			}
		}
	}
	if !hasAny {
		return
	}
	for _, st := range canonicalStages {
		m := totals[st]
		note := ""
		if st == "planned" && (queueAgg.KnownCards > 0 || depAgg.KnownCards > 0 || queueAgg.UnknownCards > 0 || depAgg.UnknownCards > 0) {
			note = fmt.Sprintf("внутри planned: очередь=%s, ожидание зависимостей=%s (подмножества planned, не складывать поверх planned)", formatOptionalDurationMS(queueAgg.TotalMS), formatOptionalDurationMS(depAgg.TotalMS))
		}
		report.Stages = append(report.Stages, StageSummary{
			Stage:        st,
			TotalMS:      m.TotalMS,
			KnownCards:   m.KnownCards,
			UnknownCards: m.UnknownCards,
			Note:         note,
		})
	}
}

func (s *analysisState) aggregateCohortComparison(report *AnalysisReport) {
	if len(report.Requests) < 2 {
		return
	}
	var closed1, blockedMulti, other []RequestAnalysis
	excludedIncomplete := 0
	for _, r := range report.Requests {
		if r.Reviews.RoundsKnown && !r.Reviews.RoundsComplete {
			excludedIncomplete++
			continue
		}
		switch {
		case r.Outcome == "закрыт" && r.Reviews.RoundsKnown && r.Reviews.RoundsComplete && r.Reviews.RoundsRecorded <= 1:
			closed1 = append(closed1, r)
		case r.Outcome == "блокировка" || (r.Reviews.RoundsKnown && r.Reviews.RoundsComplete && r.Reviews.RoundsRecorded > 1):
			blockedMulti = append(blockedMulti, r)
		default:
			other = append(other, r)
		}
	}
	if len(closed1) == 0 || len(blockedMulti) == 0 {
		return
	}
	caveat := "Наблюдаемое сопоставление двух групп на малой выборке: многораундовые заблокированные запросы могли быть изначально сложнее по объёму изменений, поэтому разница между группами не доказывает единственную причину и не задаёт форму зависимости без поэтапных данных."
	if excludedIncomplete > 0 {
		caveat += fmt.Sprintf(" Исключено из когорт по числу раундов: %d запрос(а/ов) с неполной историей ревью (next_after>0 или пропуски номеров раундов).", excludedIncomplete)
	}
	comp := &CohortComparison{
		SingleRoundClosed:         buildCohortStats("Закрыты за 1 раунд revmux", closed1, report.Totals.Usage),
		MultiRoundBlocked:         buildCohortStats("Многораундовые / блокировка", blockedMulti, report.Totals.Usage),
		ExcludedIncompleteReviews: excludedIncomplete,
		Caveat:                    caveat,
	}
	if len(other) > 0 {
		os := buildCohortStats("Прочие запросы", other, report.Totals.Usage)
		comp.Other = &os
	}
	report.CohortCompare = comp
}

func buildCohortStats(name string, reqs []RequestAnalysis, grandTotal UsageMetrics) CohortStats {
	cs := CohortStats{
		Name:        name,
		Requests:    len(reqs),
		TotalTokens: emptyCounter(0),
	}
	coordUsage := emptyUsage(0)
	devUsage := emptyUsage(0)
	for _, r := range reqs {
		cs.ACPTurns += r.Usage.ACPTurns
		if r.Reviews.RoundsKnown {
			cs.RevmuxRounds += r.Reviews.RoundsRecorded
		}
		if r.CardReturns != nil {
			cs.CardReturns += *r.CardReturns
		}
		cs.TotalTokens = mergeCounter(cs.TotalTokens, r.Usage.TotalTokens)
		coordUsage = mergeUsage(coordUsage, r.Coordinator.Usage)
		devUsage = mergeUsage(devUsage, r.Developer.Usage)
	}
	if grandTotal.ACPTurns > 0 {
		cs.TurnShare = float64Ptr(float64(cs.ACPTurns) / float64(grandTotal.ACPTurns))
	}
	cs.TotalTokensShare = roleShareRatio(cs.TotalTokens, grandTotal.TotalTokens)
	if hasCompleteCounter(cs.TotalTokens) && cs.Requests > 0 {
		cs.AvgTokensPerReq = float64Ptr(float64(*cs.TotalTokens.Total) / float64(cs.Requests))
	}
	cs.CoordAvgPerTurn = computeDerived(coordUsage).AvgTotalTokensPerTurn
	cs.DevAvgPerTurn = computeDerived(devUsage).AvgTotalTokensPerTurn
	return cs
}
