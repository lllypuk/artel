package efficiency

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// Analyze runs the unified offline efficiency analysis pipeline over loaded
// saved Artel reports and/or compact summary rows.
func Analyze(ds *Dataset) (*AnalysisReport, error) {
	if ds == nil || len(ds.Artifacts) == 0 {
		return nil, errors.New("dataset is empty")
	}

	report := &AnalysisReport{
		Title:           ds.Title,
		Notes:           append([]string(nil), ds.Notes...),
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
	if err := state.ingest(ds); err != nil {
		return nil, err
	}
	state.buildProjects(report)
	state.buildAgentSlices(report)
	state.buildRequests(report)
	state.buildAggregates(report)
	buildCompleteness(report)
	buildInsights(report)

	return report, nil
}

type requestBucket struct {
	key             string
	requestID       string
	label           string
	reqReports      []LoadedArtifact
	cardReports     []LoadedArtifact
	reviews         []RequestReview
	reviewPages     []LoadedArtifact
	transitions     []CardTransition
	transitionPages []LoadedArtifact
	summary         *LoadedArtifact
	// models are the agent groups that ran in this request, merged by key.
	models       []AgentGroupStats
	modelLinkage string
}

type analysisState struct {
	inputCount       int
	projectReports   []LoadedArtifact
	selectedProjects []*ProjectMetricsReport
	usageSourceScope string
	agentReports     []LoadedArtifact
	cardReportCount  int
	reviewRoundCount int
	transitionCount  int
	summaryRowCount  int

	buckets       map[string]*requestBucket
	bucketOrder   []string
	bundleEntries map[string]*requestBucket
	seenSummary   map[string]SummaryRequestInput
	modelGroups   []modelContribution
	warnings      []Warning
	notDouble     []string
}

func newAnalysisState() *analysisState {
	return &analysisState{
		buckets:       make(map[string]*requestBucket),
		bundleEntries: make(map[string]*requestBucket),
		seenSummary:   make(map[string]SummaryRequestInput),
	}
}

func (s *analysisState) getBucket(key, requestID, label, bundleEntryKey string, extraBundleKeys []string) *requestBucket {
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
	if bundleEntryKey != "" {
		s.bundleEntries[bundleEntryKey] = b
	}
	for _, k := range extraBundleKeys {
		if k != "" {
			s.bundleEntries[k] = b
		}
	}
	return b
}

// A deduplicated file can belong to several manifest entries. Check every
// binding before attaching fallback summaries or unlabelled empty pages.
func (s *analysisState) bindRequest(sources map[string]string, art LoadedArtifact, id string) (*requestBucket, error) {
	for _, key := range append([]string{art.BundleEntryKey}, art.BundleEntryKeys...) {
		if key == "" {
			continue
		}
		if prev := s.bundleEntries[key]; prev != nil && prev.requestID != id {
			return nil, fmt.Errorf("%s: conflicting request IDs in %s (%s) and %s (%s)", key, sources[key], prev.requestID, art.Source, id)
		}
		sources[key] = art.Source
	}
	return s.getBucket("req:"+id, id, art.Label, art.BundleEntryKey, art.BundleEntryKeys), nil
}

func (s *analysisState) ingest(ds *Dataset) error {
	sources := make(map[string]string)
	s.inputCount = len(ds.Artifacts)
	s.notDouble = append(s.notDouble, ds.DedupNotes...)
	// Pass 1: ingest structured reports, reviews, transitions, and empty pages.
	var summaries []LoadedArtifact
	for i := range ds.Artifacts {
		art := ds.Artifacts[i]
		switch art.Kind {
		case "stats_project":
			s.projectReports = append(s.projectReports, art)
		case "stats_agents":
			s.agentReports = append(s.agentReports, art)
		case "stats_request":
			b, err := s.bindRequest(sources, art, art.Request.RequestID)
			if err != nil {
				return err
			}
			b.reqReports = append(b.reqReports, art)
		case "stats_task":
			s.cardReportCount++
			b, err := s.bindRequest(sources, art, art.Card.RequestID)
			if err != nil {
				return err
			}
			b.cardReports = append(b.cardReports, art)
		case "request_reviews", "request_review":
			s.reviewRoundCount += len(art.Reviews)
			for _, rev := range art.Reviews {
				b, err := s.bindRequest(sources, art, rev.RequestID)
				if err != nil {
					return err
				}
				b.reviews = append(b.reviews, rev)
				b.reviewPages = append(b.reviewPages, art)
			}
		case "card_transitions":
			s.transitionCount += len(art.Transitions)
			seenBuckets := make(map[string]bool)
			for _, tr := range art.Transitions {
				b, err := s.bindRequest(sources, art, tr.RequestID)
				if err != nil {
					return err
				}
				b.transitions = append(b.transitions, tr)
				if !seenBuckets[b.key] {
					seenBuckets[b.key] = true
					b.transitionPages = append(b.transitionPages, art)
				}
			}
		case "empty_page":
			if art.NextAfter > 0 {
				s.warnings = append(s.warnings, Warning{
					Code:    "incomplete_empty_page_pagination",
					Scope:   art.Source,
					Message: fmt.Sprintf("Пустая страница %s содержит next_after=%d; выгрузка может быть неполной.", art.Source, art.NextAfter),
				})
			}
		case "summary_row":
			summaries = append(summaries, art)
		}
	}
	s.ingestSummaries(summaries)
	s.attachEmptyReviewPages(ds)
	return nil
}

func (s *analysisState) attachEmptyReviewPages(ds *Dataset) {
	// Empty pages can precede both the metrics report and its fallback summary.
	for _, art := range ds.Artifacts {
		for _, key := range art.EmptyReviewKeys {
			b := s.bundleEntries[key]
			if b == nil {
				b = s.getBucket(fmt.Sprintf("bundle:%03d", len(s.bucketOrder)+1), "", art.Label, key, nil)
			}
			art.Kind = "request_reviews"
			b.reviewPages = append(b.reviewPages, art)
		}
	}
}

// Resolve UUIDs first so a table row can match a bundle in either order.
func (s *analysisState) ingestSummaries(summaries []LoadedArtifact) {
	// Every snapshot is a potential alias, even when its counters are
	// superseded by a detailed report. An empty key marks distinct UUIDs.
	linked := make(map[summaryIdentity]string)
	for _, art := range summaries {
		b := s.bundleEntries[art.BundleEntryKey]
		if b == nil || b.requestID == "" {
			continue
		}
		id := identityOf(*art.Summary)
		if prev, seen := linked[id]; seen && prev != b.key {
			linked[id] = ""
		} else {
			linked[id] = b.key
		}
		if len(b.reqReports) == 0 && len(b.cardReports) == 0 {
			s.ingestSummaryRow(art, b, b.key)
		}
	}
	for _, art := range summaries {
		if b := s.bundleEntries[art.BundleEntryKey]; b != nil && b.requestID != "" {
			continue
		}
		key, matched := linked[identityOf(*art.Summary)]
		switch {
		case matched && key == "":
			s.warnings = append(s.warnings, Warning{Code: "ambiguous_summary_input", Scope: art.Summary.Label, Message: "Строка совпала с несколькими UUID. Запросы сохранены отдельно, строка без UUID исключена из суммы."})
			continue
		case matched:
			s.warnings = append(s.warnings, Warning{Code: "duplicate_summary_input", Scope: art.Summary.Label, Message: "Сводка совпала с выгрузкой по UUID и не суммируется повторно."})
		default:
			key = "label:" + summaryLabel(art)
			s.ingestSummaryRow(art, nil, key)
		}
		if art.BundleEntryKey != "" {
			s.bundleEntries[art.BundleEntryKey] = s.buckets[key]
		}
	}
}

func summaryLabel(art LoadedArtifact) string {
	return strings.ToLower(strings.TrimSpace(art.Summary.Label))
}

func (s *analysisState) ingestSummaryRow(art LoadedArtifact, linked *requestBucket, dedupKey string) {
	row := *art.Summary
	if prev, exists := s.seenSummary[dedupKey]; exists {
		if identityOf(prev) == identityOf(row) {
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
	s.seenSummary[dedupKey] = row
	s.summaryRowCount++
	copied := art
	if linked != nil {
		linked.summary = &copied
		if linked.label == "" {
			linked.label = row.Label
		}
		return
	}
	key := fmt.Sprintf("sum:%03d:%s", s.summaryRowCount, row.Label)
	b := s.getBucket(key, "", row.Label, art.BundleEntryKey, art.BundleEntryKeys)
	s.buckets[dedupKey] = b
	b.summary = &copied
}

// summaryIdentity compares optional measurements by value. Valid token
// counts are nonnegative, so -1 is distinct from a measured zero.
type summaryIdentity struct {
	label, outcome                               string
	rounds, returns, coordTurns, devTurns        int
	coordTotal, coordCached, devTotal, devCached int64
}

func identityOf(r SummaryRequestInput) summaryIdentity {
	value := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	return summaryIdentity{
		label: strings.ToLower(strings.TrimSpace(r.Label)), outcome: normalizeOutcome(r.Outcome),
		rounds: r.RevmuxRounds, returns: r.CardReturns, coordTurns: r.Coordinator.ACPTurns, devTurns: r.Developer.ACPTurns,
		coordTotal: value(r.Coordinator.TotalTokens), coordCached: value(r.Coordinator.CachedReadTokens),
		devTotal: value(r.Developer.TotalTokens), devCached: value(r.Developer.CachedReadTokens),
	}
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
				return compareInstants(list[i].Project.Window.AsOf, list[j].Project.Window.AsOf) < 0
			})
			s.warnings = append(s.warnings, Warning{
				Code:    "project_scope_overlap",
				Scope:   pid,
				Message: fmt.Sprintf("Передано %d отчётов stats project для проекта %s; для сводки проекта взят последний снимок (as_of=%s) без суммирования.", len(list), pid, list[len(list)-1].Project.Window.AsOf),
			})
		}
		p := list[len(list)-1].Project
		s.selectedProjects = append(s.selectedProjects, p)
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
}

func (s *analysisState) buildRequests(report *AnalysisReport) {
	for _, key := range s.bucketOrder {
		b := s.buckets[key]
		ra := s.analyzeBucket(b)
		if ra.Reviews.DetailsComplete {
			ra.Reviews.ReviewOutcomeTotals = ra.Reviews.Observed.totals()
		}
		ra.Reviews.FirstRound = classifyFirstRound(ra.Reviews)
		ra.Models, ra.ModelAttribution = buildRequestModels(b.models, ra.ModelsCoverTurns)
		for _, g := range b.models {
			s.modelGroups = append(s.modelGroups, modelContribution{group: g, requestKey: b.key, linkage: b.modelLinkage})
		}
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

	revView := RequestReviewView{
		RoundsRecorded:  intPtr(row.RevmuxRounds),
		RoundsKnown:     true,
		RoundsComplete:  true,
		DetailsComplete: row.RevmuxRounds == 0,
		DetailedRounds:  []ReviewRoundSummary{},
	}
	if len(b.reviewPages) > 0 || len(b.reviews) > 0 {
		revView = s.reconcileSummaryReviews(row.Label, row.RevmuxRounds, b.requestID, b.reviews, b.reviewPages)
	}

	trCount, trReturns, trIncomplete := s.summarizeBucketTransitions(b.requestID, b.transitions, b.transitionPages)
	ra := RequestAnalysis{
		Key:                 b.key,
		RequestID:           b.requestID,
		Label:               row.Label,
		SourceKind:          "summary_aggregate",
		Outcome:             normalizeOutcome(row.Outcome),
		UsageKnown:          true,
		UsageComplete:       true,
		ACPTurns:            intPtr(totalUsage.ACPTurns),
		Usage:               usagePtr(totalUsage),
		Derived:             computeDerived(totalUsage),
		Coordinator:         RoleSnapshot{UsageKnown: true, ACPTurns: intPtr(coordUsage.ACPTurns), Usage: usagePtr(coordUsage), Derived: computeDerived(coordUsage)},
		Developer:           RoleSnapshot{UsageKnown: true, ACPTurns: intPtr(devUsage.ACPTurns), Usage: usagePtr(devUsage), Derived: computeDerived(devUsage)},
		CardReturns:         &cardReturns,
		CardReturnsComplete: true,
		Cards:               []CardAnalysis{},
		Reviews:             revView,
		ReworkAttribution: ReworkCostAttribution{
			MethodNote: "Сводка содержит только общие агрегаты по ролям без разбивки по карточкам и периодам [from, to); точная доля расходов на исправления по этому вводу не выделяется.",
		},
		TransitionCount:       trCount,
		ReturnTransitions:     trReturns,
		TransitionsIncomplete: trIncomplete,
		Note:                  row.Note,
	}
	ra.DevTokenShare = roleShareRatio(devUsage.TotalTokens, totalUsage.TotalTokens)
	return ra
}

func (s *analysisState) reconcileSummaryReviews(label string, summaryRounds int, requestID string, raw []RequestReview, pages []LoadedArtifact) RequestReviewView {
	detailed := s.analyzeReviews(requestID, raw, pages, true)
	detCount := len(detailed.DetailedRounds)
	maxRound := 0
	for _, rd := range detailed.DetailedRounds {
		if rd.Round > maxRound {
			maxRound = rd.Round
		}
	}
	provenLowerBound := detCount
	if maxRound > provenLowerBound {
		provenLowerBound = maxRound
	}
	switch {
	case provenLowerBound > summaryRounds:
		s.warnings = append(s.warnings, Warning{
			Code:    "summary_review_count_mismatch",
			Scope:   label,
			Message: fmt.Sprintf("В сводке «%s» указано раундов revmux=%d, но загруженные детали доказывают не менее %d раундов (деталей=%d, макс. номер=%d); сохранена наибольшая доказанная нижняя граница (%d), полнота не подтверждена.", label, summaryRounds, provenLowerBound, detCount, maxRound, provenLowerBound),
		})
		detailed.RoundsRecorded = intPtr(provenLowerBound)
		detailed.RoundsKnown = true
		detailed.RoundsComplete = false
		detailed.DetailsComplete = false
		return detailed
	case detailed.PaginationIncomplete && provenLowerBound >= summaryRounds:
		s.warnings = append(s.warnings, Warning{
			Code:    "summary_review_count_mismatch",
			Scope:   label,
			Message: fmt.Sprintf("В сводке «%s» указано раундов revmux=%d, но список reviews с неподтверждённым окончанием уже покрывает не менее %d раундов; полнота числа раундов и деталей не подтверждена.", label, summaryRounds, provenLowerBound),
		})
		detailed.RoundsRecorded = intPtr(provenLowerBound)
		detailed.RoundsKnown = true
		detailed.RoundsComplete = false
		detailed.DetailsComplete = false
		return detailed
	case detailed.DetailsComplete && detCount < summaryRounds:
		s.warnings = append(s.warnings, Warning{
			Code:    "summary_review_count_mismatch",
			Scope:   label,
			Message: fmt.Sprintf("В сводке «%s» указано раундов revmux=%d, а в выгруженном списке reviews=%d (возможно, устаревший снимок с next_after=0); сохранено большее известное число (%d), полнота раундов и деталей не подтверждена.", label, summaryRounds, detCount, summaryRounds),
		})
		detailed.RoundsRecorded = intPtr(summaryRounds)
		detailed.RoundsKnown = true
		detailed.RoundsComplete = false
		detailed.DetailsComplete = false
		return detailed
	case detailed.DetailsComplete && detCount == summaryRounds && maxRound == summaryRounds:
		return detailed
	default:
		// Keep the known total round count from summary while marking detailed list incomplete.
		detailed.RoundsRecorded = intPtr(summaryRounds)
		detailed.RoundsKnown = true
		detailed.RoundsComplete = true
		detailed.DetailsComplete = false
		return detailed
	}
}

func (s *analysisState) analyzeCardOnlyBucket(b *requestBucket) RequestAnalysis {
	label := b.label
	if label == "" {
		label = b.requestID
	}
	dedupCards := s.deduplicateCardReports(b.cardReports, b.requestID)
	usage := emptyUsage(0)
	var devEffort EffortMetric
	window := &dedupCards[0].Window
	var reliability ReliabilityMetrics
	cards := make([]CardAnalysis, 0, len(dedupCards))
	totalReturns := 0
	var cardGroups []AgentGroupStats
	for _, c := range dedupCards {
		if window != nil && !sameWindowBounds(*window, c.Window) {
			window = nil
		}
		usage = mergeUsage(usage, c.Usage)
		devEffort = mergeEffort(devEffort, c.DeveloperEffort, false)
		reliability = mergeReliability(reliability, c.Reliability)
		totalReturns += c.Quality.ReworkReturns
		cards = append(cards, CardAnalysis{
			CardID:                 c.CardID,
			State:                  c.Flow.State,
			LeadTimeMS:             copyInt64Ptr(c.Flow.LeadTimeMS),
			ReviewSubmissions:      c.Quality.ReviewSubmissions,
			ReviewReturns:          c.Quality.ReviewReturns,
			ReworkReturns:          c.Quality.ReworkReturns,
			FirstPassAccepted:      copyBoolPtr(c.Quality.FirstPassAccepted),
			DeveloperEffort:        c.DeveloperEffort,
			Usage:                  c.Usage,
			Derived:                computeDerived(c.Usage),
			StageTime:              c.Flow.StageTime,
			QueueTimeInPeriod:      c.Flow.QueueTimeInPeriod,
			DependencyWaitInPeriod: c.Flow.DependencyWaitInPeriod,
		})
		cardGroups = append(cardGroups, c.Agents...)
	}
	b.models, b.modelLinkage = mergeAgentGroups(cardGroups), ModelLinkageTask
	revView := s.analyzeReviews(b.requestID, b.reviews, b.reviewPages, false)
	reworkAttr := s.computeReworkAttribution(cards, nil, revView)
	trCount, trReturns, trIncomplete := s.summarizeBucketTransitions(b.requestID, b.transitions, b.transitionPages)
	return RequestAnalysis{
		Key:                   b.key,
		RequestID:             b.requestID,
		ProjectID:             dedupCards[0].ProjectID,
		Label:                 label,
		SourceKind:            "stats_task_only",
		Reliability:           &reliability,
		Outcome:               "неизвестно (только карточки)",
		Window:                window,
		UsageKnown:            true,
		UsageComplete:         false,
		ACPTurns:              intPtr(usage.ACPTurns),
		Usage:                 usagePtr(usage),
		Derived:               computeDerived(usage),
		Coordinator:           RoleSnapshot{UsageKnown: false, ACPTurns: nil, Usage: nil, Derived: computeDerived(emptyUsage(0))},
		Developer:             RoleSnapshot{UsageKnown: true, ACPTurns: intPtr(usage.ACPTurns), Usage: usagePtr(usage), Derived: computeDerived(usage), Effort: &devEffort},
		CardReturns:           &totalReturns,
		CardReturnsComplete:   false,
		Cards:                 cards,
		Reviews:               revView,
		ReworkAttribution:     reworkAttr,
		TransitionCount:       trCount,
		ReturnTransitions:     trReturns,
		TransitionsIncomplete: trIncomplete,
		Note:                  "Входные данные содержат только отчёты stats task (усилия разработчика по карточкам); область координатора и полный список карточек запроса отсутствуют.",
	}
}

func (s *analysisState) analyzeReviewsOnlyBucket(b *requestBucket) RequestAnalysis {
	label := b.label
	if label == "" {
		label = b.requestID
	}
	revView := s.analyzeReviews(b.requestID, b.reviews, b.reviewPages, false)
	trCount, trReturns, trIncomplete := s.summarizeBucketTransitions(b.requestID, b.transitions, b.transitionPages)
	return RequestAnalysis{
		Key:                 b.key,
		RequestID:           b.requestID,
		Label:               label,
		SourceKind:          "reviews_only",
		Outcome:             "неизвестно (только история ревью)",
		UsageKnown:          false,
		UsageComplete:       false,
		ACPTurns:            nil,
		Usage:               nil,
		Derived:             computeDerived(emptyUsage(0)),
		Coordinator:         RoleSnapshot{UsageKnown: false, ACPTurns: nil, Usage: nil, Derived: computeDerived(emptyUsage(0))},
		Developer:           RoleSnapshot{UsageKnown: false, ACPTurns: nil, Usage: nil, Derived: computeDerived(emptyUsage(0))},
		CardReturns:         nil,
		CardReturnsComplete: false,
		Cards:               []CardAnalysis{},
		Reviews:             revView,
		ReworkAttribution: ReworkCostAttribution{
			MethodNote: "Есть только история ревью без отчётов stats request; расход токенов и ходов ACP неизвестен.",
		},
		TransitionCount:       trCount,
		ReturnTransitions:     trReturns,
		TransitionsIncomplete: trIncomplete,
	}
}

func (s *analysisState) analyzeRequestReportsBucket(b *requestBucket) RequestAnalysis {
	label := b.label
	if label == "" {
		label = b.requestID
	}
	// Stabilize selection between simultaneous exports with identical bounds.
	sort.SliceStable(b.reqReports, func(i, j int) bool { return b.reqReports[i].Source < b.reqReports[j].Source })
	primary, slices, subWindows := s.reconcileRequestWindows(b.requestID, b.reqReports)
	if len(b.cardReports) > 0 {
		s.notDouble = append(s.notDouble, fmt.Sprintf("Отчёты stats task для запроса %s не суммировались с stats request (карточки уже входят в stats request).", label))
	}

	var usage UsageMetrics
	var effort RoleEffortSummary
	var waits WaitMetric
	var quality QualityMetrics
	var autonomy RequestAutonomyMetrics
	var reliability ReliabilityMetrics
	var agents []AgentGroupStats
	var cards []CardAnalysis
	var winCopy MetricsWindow
	// A result summed over several windows is known only when every window
	// carried its fields; a merged zero may hide a section left out.
	ownerHelpKnown, blocksKnown := true, true

	if len(slices) > 0 {
		usage = emptyUsage(0)
		latest := primary
		for _, sl := range slices {
			if compareInstants(sl.Window.AsOf, latest.Window.AsOf) > 0 {
				latest = sl
			}
			usage = mergeUsage(usage, sl.Usage)
			effort = mergeRoleEffort(effort, sl.Effort, true)
			waits = mergeWaitSum(waits, sl.Waits)
			reliability = mergeReliability(reliability, snapshotReliability(sl.Reliability, sl.Window, primary.Window))
			ownerHelpKnown = ownerHelpKnown && sl.Present.OwnerHelp
			blocksKnown = blocksKnown && sl.Present.Reliability
		}
		// Outstanding assignments are a snapshot, not an interval count.
		waits.UnknownBlockIntervals = latest.Waits.UnknownBlockIntervals
		if reliability.OutcomesIncomplete {
			s.warnings = append(s.warnings, Warning{Code: "stale_open_claims", Scope: b.requestID, Message: "В ранней выгрузке остались открытые ходы. Их исходы, токены и стоимость могут отсутствовать. Обновите выгрузку за период назначения этих ходов."})
		}
		agents = mergeRequestAgentsAcrossDisjointSlices(slices)
		quality = mergeQualityAcrossDisjointSlices(slices)
		autonomy = mergeRequestAutonomyAcrossDisjointSlices(slices)
		cards = mergeCardsAcrossDisjointSlices(slices)
		winCopy = combinedWindowSpan(slices)
	} else {
		usage = primary.Usage
		effort = primary.Effort
		waits = primary.Waits
		quality = primary.Quality
		autonomy = primary.Autonomy
		reliability = primary.Reliability
		agents = primary.Agents
		cards = make([]CardAnalysis, 0, len(primary.Cards))
		for _, c := range primary.Cards {
			cards = append(cards, cardSummaryToAnalysis(c))
		}
		winCopy = primary.Window
		ownerHelpKnown, blocksKnown = primary.Present.OwnerHelp, primary.Present.Reliability
	}

	b.models, b.modelLinkage = agents, ModelLinkageRequest
	coordUsage, devUsage, covered := splitUsageByRole(agents, usage.ACPTurns)
	claimsKnown := effort.Coordinator.ClaimedTurns+effort.Developer.ClaimedTurns == usage.ACPTurns
	if !covered {
		s.warnings = append(s.warnings, Warning{Code: "incomplete_role_usage", Scope: b.requestID, Message: "Группы агентов не покрывают ходы запроса. Для числа ходов по ролям доступны только подтверждённые назначения."})
	}

	revView := s.analyzeReviews(b.requestID, b.reviews, b.reviewPages, false)
	periodViews := buildPeriodSliceViews(slices, subWindows)
	reworkAttr := s.computeReworkAttribution(cards, periodViews, revView)
	trCount, trReturns, trIncomplete := s.summarizeBucketTransitions(b.requestID, b.transitions, b.transitionPages)

	returns := quality.ReworkReturns
	outcome := s.snapshotOutcome(primary, b.reqReports)

	ra := RequestAnalysis{
		Key:        b.key,
		RequestID:  primary.RequestID,
		ProjectID:  primary.ProjectID,
		Label:      label,
		SourceKind: "stats_request",
		Outcome:    outcome,
		// Section 5 reads the state of the exported snapshot alone. Outcome
		// may be an annotation of a bundle manifest, which stays with the
		// summary sections.
		SnapshotOutcome:       deriveRequestOutcome(primary, ""),
		Window:                &winCopy,
		PeriodSlices:          periodViews,
		LeadTimeMS:            copyInt64Ptr(primary.Flow.LeadTimeMS),
		OpenElapsedMS:         copyInt64Ptr(primary.Flow.OpenElapsedMS),
		UsageKnown:            true,
		UsageComplete:         !reliability.OutcomesIncomplete,
		ACPTurns:              intPtr(usage.ACPTurns),
		Usage:                 usagePtr(usage),
		Derived:               computeDerived(usage),
		Coordinator:           requestRole(coordUsage, effort.Coordinator, covered, claimsKnown),
		Developer:             requestRole(devUsage, effort.Developer, covered, claimsKnown),
		Effort:                &effort,
		Waits:                 &waits,
		Quality:               &quality,
		Autonomy:              &autonomy,
		Reliability:           &reliability,
		CardReturns:           &returns,
		CardReturnsComplete:   true,
		Cards:                 cards,
		Reviews:               revView,
		ReworkAttribution:     reworkAttr,
		TransitionCount:       trCount,
		ReturnTransitions:     trReturns,
		TransitionsIncomplete: trIncomplete,
		StateKnown:            requestStateKnown(primary),
		OwnerHelpKnown:        ownerHelpKnown,
		BlocksFailuresKnown:   blocksKnown,
		// A turn that no group accounts for may have run on a model the
		// export does not show.
		ModelsCoverTurns: covered,
	}
	if covered && ra.UsageComplete {
		ra.DevTokenShare = roleShareRatio(devUsage.TotalTokens, usage.TotalTokens)
	}
	return ra
}

// requestStateKnown reports whether the selected snapshot carries the fields
// that the request state is read from: flow.state, and for an open request
// the live blocked count, unless the window ended in the past.
func requestStateKnown(primary *RequestMetricsReport) bool {
	if !primary.Present.State {
		return false
	}
	return domain.IsRequestClosed(primary.Flow.State) || primary.Present.BlockedCount || isHistoricalWindow(primary.Window)
}

// reconcileRequestWindows selects a snapshot, additive periods and attribution
// windows. Contained windows only refine attribution. Disjoint continuations
// extend a snapshot, and a complete partition may replace it. Overlapping
// attribution windows must never be summed.
func (s *analysisState) reconcileRequestWindows(requestID string, arts []LoadedArtifact) (*RequestMetricsReport, []*RequestMetricsReport, []*RequestMetricsReport) {
	if len(arts) == 1 {
		r := arts[0].Request
		if r.Window.From != nil || r.Window.To != nil {
			return r, nil, []*RequestMetricsReport{r}
		}
		return r, nil, nil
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

	if len(fullLifetime) > 0 {
		return s.reconcileWithUnboundedSnapshots(requestID, fullLifetime, bounded)
	}

	bounded = s.deduplicateBoundedSubWindows(requestID, bounded)
	if len(bounded) == 1 {
		return bounded[0], nil, bounded
	}
	sortReportsByPeriod(bounded)
	if !hasPairwiseReportWindowOverlap(bounded) {
		s.warnDisjointWindowGaps(requestID, bounded)
		return bounded[len(bounded)-1], bounded, nil
	}
	sortReportsByAsOf(bounded)
	s.warnings = append(s.warnings, Warning{
		Code:    "scope_overlap",
		Scope:   requestID,
		Message: fmt.Sprintf("Пересекающиеся окна stats request для запроса %s (%d отчётов); для итогов взят последний снимок (as_of=%s) без двойного счёта.", requestID, len(bounded), bounded[len(bounded)-1].Window.AsOf),
	})
	return bounded[len(bounded)-1], nil, nil
}

func classifySnapshotWindows(latestFull *RequestMetricsReport, bounded []*RequestMetricsReport) (contained, afterFull, straddling []*RequestMetricsReport) {
	fullPW := parseWindow(latestFull.Window)

	for _, b := range bounded {
		bpw := parseWindow(b.Window)
		if !fullPW.valid || !bpw.valid {
			straddling = append(straddling, b)
			continue
		}
		switch {
		case !bpw.effectiveEnd().After(fullPW.asOf):
			contained = append(contained, b)
		case bpw.hasFrom && !bpw.from.Before(fullPW.asOf):
			afterFull = append(afterFull, b)
		default:
			straddling = append(straddling, b)
		}
	}

	return contained, afterFull, straddling
}

// reconcileWithUnboundedSnapshots respects that a snapshot without from/to is
// still bounded above by its own as_of. A newer partition covering its
// lifetime can replace it, even at the exact same end time. Otherwise:
//   - Bounded reports with effectiveEnd <= latestFull.as_of are true sub-windows
//     (used strictly for window attribution, never summed into latestFull).
//   - Bounded reports with from >= latestFull.as_of are proven disjoint periods
//     after latestFull (combined chronologically with explicit gap warnings).
//   - Any bounded report straddling latestFull.as_of overlaps it and is never summed.
func (s *analysisState) reconcileWithUnboundedSnapshots(requestID string, fullLifetime, bounded []*RequestMetricsReport) (*RequestMetricsReport, []*RequestMetricsReport, []*RequestMetricsReport) {
	sortReportsByAsOf(fullLifetime)
	latestFull := fullLifetime[len(fullLifetime)-1]
	if len(fullLifetime) > 1 {
		s.warnings = append(s.warnings, Warning{
			Code:    "scope_overlap",
			Scope:   requestID,
			Message: fmt.Sprintf("Найдено %d полных снимков stats request для запроса %s; взят последний (as_of=%s), дубликаты не суммировались.", len(fullLifetime), requestID, latestFull.Window.AsOf),
		})
	}
	if len(bounded) == 0 {
		return latestFull, nil, nil
	}
	bounded = s.deduplicateBoundedSubWindows(requestID, bounded)
	sortReportsByPeriod(bounded)
	if replacement := replacementWindows(latestFull, bounded); len(replacement) > 0 {
		if len(replacement) < len(bounded) && hasPairwiseReportWindowOverlap(bounded) {
			s.warnings = append(s.warnings, Warning{Code: "scope_overlap", Scope: requestID, Message: "Вложенные окна сохранены для атрибуции и исключены из суммы."})
		}
		if len(replacement) == 1 {
			return replacement[0], nil, bounded
		}
		s.warnDisjointWindowGaps(requestID, replacement)
		s.notDouble = append(s.notDouble, fmt.Sprintf("Обновлённые окна запроса %s покрывают период полного снимка. Снимок не суммировался с ними.", requestID))
		return replacement[len(replacement)-1], replacement, bounded
	}

	contained, afterFull, straddling := classifySnapshotWindows(latestFull, bounded)
	if len(straddling) == 0 && len(afterFull) == 0 {
		if hasPairwiseReportWindowOverlap(contained) {
			s.warnings = append(s.warnings, Warning{
				Code:    "scope_overlap",
				Scope:   requestID,
				Message: fmt.Sprintf("Частично пересекающиеся подокна [from, to) для запроса %s (%d шт.) не будут суммироваться при оценке окна после ревью.", requestID, len(contained)),
			})
		}
		s.notDouble = append(s.notDouble, fmt.Sprintf("Оконные срезы [from, to) для запроса %s (%d шт.) использованы только для атрибуции периодов и не суммировались с полным отчётом запроса.", requestID, len(contained)))
		return latestFull, nil, contained
	}

	if len(straddling) == 0 && len(afterFull) > 0 && !hasPairwiseReportWindowOverlap(afterFull) {
		combined := make([]*RequestMetricsReport, 0, 1+len(afterFull))
		combined = append(combined, latestFull)
		combined = append(combined, afterFull...)
		s.warnDisjointWindowGaps(requestID, combined)
		if len(contained) > 0 {
			s.notDouble = append(s.notDouble, fmt.Sprintf("Вложенные подокна [from, to) для запроса %s (%d шт.) сохранены для атрибуции периодов и не суммировались с полным снимком.", requestID, len(contained)))
		}
		return combined[len(combined)-1], combined, contained
	}

	s.warnings = append(s.warnings, Warning{
		Code:    "scope_overlap",
		Scope:   requestID,
		Message: fmt.Sprintf("Снимок stats request без from/to (ограничен as_of=%s) перекрывается с более поздним или пересекающимся окном для запроса %s; сохранён полный снимок как основа итогов без двойного счёта, а оконные срезы (%d шт.) оставлены отдельно для атрибуции периодов.", latestFull.Window.AsOf, requestID, len(bounded)),
	})
	return latestFull, nil, bounded
}

func (s *analysisState) warnDisjointWindowGaps(requestID string, ordered []*RequestMetricsReport) {
	for i := 0; i+1 < len(ordered); i++ {
		prevEnd := parseWindow(ordered[i].Window).effectiveEnd()
		nextPW := parseWindow(ordered[i+1].Window)
		if nextPW.valid && nextPW.hasFrom && nextPW.from.After(prevEnd) {
			s.warnings = append(s.warnings, Warning{
				Code:    "window_gap",
				Scope:   requestID,
				Message: fmt.Sprintf("Между непересекающимися окнами запроса %s имеется непокрытый интервал (%s .. %s); события в этом промежутке не вошли в итог.", requestID, prevEnd.Format(time.RFC3339Nano), nextPW.from.Format(time.RFC3339Nano)),
			})
		}
	}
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
				if compareInstants(item.Window.AsOf, prev.Window.AsOf) > 0 {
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
			return compareInstants(list[i].Window.AsOf, list[j].Window.AsOf) < 0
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

func (s *analysisState) analyzeReviews(requestID string, raw []RequestReview, pages []LoadedArtifact, hasIndependentTotal bool) RequestReviewView {
	view := RequestReviewView{
		DetailedRounds: []ReviewRoundSummary{},
	}
	if len(raw) == 0 {
		if len(pages) > 0 {
			s.checkReviewCompleteness(requestID, &view, nil, 0, pages, hasIndependentTotal)
			if view.DetailsComplete {
				view.RoundsRecorded = intPtr(0)
				view.RoundsKnown = true
			}
		}
		return view
	}
	dedup := s.deduplicateSortedReviews(requestID, raw)
	view.RoundsRecorded = intPtr(len(dedup))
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
		view.Observed.TotalGatingFindings += rev.GatingCount
		if rev.RetryOf != "" {
			view.Observed.RetryRounds++
		}
		if rev.FindingsTruncated {
			s.warnings = append(s.warnings, Warning{
				Code:    "truncated_review_findings",
				Scope:   requestID + "/" + rev.ID,
				Message: fmt.Sprintf("В раунде %d ревью запроса %s список замечаний усечён (findings_truncated=true); число findings является нижней оценкой.", rev.Round, requestID),
			})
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
	s.checkReviewCompleteness(requestID, &view, seenRounds, maxRound, pages, hasIndependentTotal)
	return view
}

func tallyReviewState(view *RequestReviewView, state string) {
	switch state {
	case "passed":
		view.Observed.PassedRounds++
	case "failed":
		view.Observed.FailedRounds++
	case "degraded":
		view.Observed.DegradedRounds++
	case "error", "interrupted":
		view.Observed.ErrorOrInterrupted++
	}
}

func (s *analysisState) checkReviewCompleteness(requestID string, view *RequestReviewView, seenRounds map[int]bool, maxRound int, pages []LoadedArtifact, hasIndependentTotal bool) {
	listed, missingCount := computeMissingRounds(seenRounds, maxRound)
	view.MissingRoundNumbers = listed
	view.MissingRoundCount = missingCount
	if missingCount > 0 {
		suffix := ""
		if missingCount > len(listed) {
			suffix = fmt.Sprintf(" (показаны первые %d из %d)", len(listed), missingCount)
		}
		s.warnings = append(s.warnings, Warning{
			Code:    "missing_review_rounds",
			Scope:   requestID,
			Message: fmt.Sprintf("В истории ревью запроса %s отсутствуют номера раундов %v%s (возможна неполная выгрузка страниц).", requestID, listed, suffix),
		})
	}
	terminatedList, unclosed := evaluateReviewPagination(pages, requestID, maxRound)
	if unclosed {
		view.PaginationIncomplete = true
		s.warnings = append(s.warnings, Warning{
			Code:    "incomplete_review_pagination",
			Scope:   requestID,
			Message: fmt.Sprintf("Выгрузка requests reviews для запроса %s не подтверждает конец истории на последнем известном раунде.", requestID),
		})
	}
	if !terminatedList && !unclosed && !hasIndependentTotal {
		s.warnings = append(s.warnings, Warning{
			Code:    "single_review_detail_incomplete",
			Scope:   requestID,
			Message: fmt.Sprintf("Для запроса %s загружены только отдельные записи requests review без завершённого списка requests reviews (next_after=0); полнота истории раундов не подтверждена.", requestID),
		})
	}
	view.DetailsComplete = terminatedList && !view.PaginationIncomplete && missingCount == 0
	view.RoundsComplete = view.DetailsComplete || (hasIndependentTotal && !view.PaginationIncomplete)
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
		ID:                rev.ID,
		Round:             rev.Round,
		Cycle:             rev.Cycle,
		Profile:           rev.Profile,
		State:             rev.State,
		GatePassed:        rev.GatePassed,
		GatingCount:       rev.GatingCount,
		FindingsCount:     len(rev.Findings),
		FindingsTruncated: rev.FindingsTruncated,
		SeverityCounts:    sev,
		DegradedSources:   degraded,
		RetryOf:           rev.RetryOf,
		StopReason:        rev.StopReason,
		QueueWaitMS:       parseTimestampPairMS(rev.CreatedAt, rev.StartedAt),
		ExecDurationMS:    parseTimestampPairMS(rev.StartedAt, rev.FinishedAt),
		TotalDurationMS:   parseTimestampPairMS(rev.CreatedAt, rev.FinishedAt),
		CreatedAt:         rev.CreatedAt,
		StartedAt:         rev.StartedAt,
		FinishedAt:        rev.FinishedAt,
	}
}

func (s *analysisState) summarizeBucketTransitions(requestID string, raw []CardTransition, pages []LoadedArtifact) (int, int, bool) {
	transitions := deduplicateTransitions(raw)
	incomplete, incompleteCards := evaluateTransitionPagination(pages, requestID)
	for _, cid := range incompleteCards {
		s.warnings = append(s.warnings, Warning{
			Code:    "incomplete_transition_pagination",
			Scope:   requestID + "/" + cid,
			Message: fmt.Sprintf("История переходов карточки %s (запрос %s) содержит незакрытую пагинацию (next_after>0); число переходов и возвратов по переходам неполное.", cid, requestID),
		})
	}
	return len(transitions), countReturnTransitions(transitions), incomplete
}

func buildPeriodSliceViews(disjoint, subWindows []*RequestMetricsReport) []PeriodSliceView {
	combined := make([]*RequestMetricsReport, 0, len(disjoint)+len(subWindows))
	combined = append(combined, disjoint...)
	for _, sub := range subWindows {
		dup := false
		for _, prev := range combined {
			if sameWindowBounds(prev.Window, sub.Window) && compareInstants(prev.Window.AsOf, sub.Window.AsOf) == 0 {
				dup = true
				break
			}
		}
		if !dup {
			combined = append(combined, sub)
		}
	}
	if len(combined) == 0 {
		return nil
	}
	out := make([]PeriodSliceView, 0, len(combined))
	for _, r := range combined {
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

func (s *analysisState) computeReworkAttribution(cards []CardAnalysis, slices []PeriodSliceView, revView RequestReviewView) ReworkCostAttribution {
	attr := ReworkCostAttribution{}
	tallyReworkCards(&attr, cards)

	if len(slices) > 0 && len(revView.DetailedRounds) > 0 {
		attributePostRoundOneWindow(&attr, slices, revView)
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
		switch {
		case c.ReworkReturns > 0 || c.ReviewReturns > 0 || (c.FirstPassAccepted != nil && !*c.FirstPassAccepted):
			attr.ReworkedCardCount++
			reworked = mergeUsage(reworked, c.Usage)
		case c.FirstPassAccepted != nil && *c.FirstPassAccepted:
			attr.FirstPassCardCount++
			firstPass = mergeUsage(firstPass, c.Usage)
		default:
			attr.UnclassifiedCardCount++
		}
	}
	if attr.ReworkedCardCount > 0 {
		attr.ReworkedCardsDevUsage = &reworked
	}
	if attr.FirstPassCardCount > 0 {
		attr.FirstPassCardsDevUsage = &firstPass
	}
}

func attributePostRoundOneWindow(attr *ReworkCostAttribution, slices []PeriodSliceView, revView RequestReviewView) {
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
	attr.MethodNote = fmt.Sprintf("Оценка расхода в непересекающемся окне после раунда 1 revmux (state=%s, from >= %s): может включать повтор ревью и восстановление, а не только исправления кода; не суммируется повторно с полным итогом.", r1.State, r1.FinishedAt)
}

func requestRole(usage UsageMetrics, effort EffortMetric, covered, claimsKnown bool) RoleSnapshot {
	snapshot := RoleSnapshot{Effort: &effort}
	if covered {
		snapshot.UsageKnown = true
		snapshot.Usage = usagePtr(usage)
		snapshot.Derived = computeDerived(usage)
		snapshot.ACPTurns = intPtr(usage.ACPTurns)
	} else if claimsKnown {
		snapshot.ACPTurns = intPtr(effort.ClaimedTurns)
	}
	return snapshot
}

func splitUsageByRole(agents []AgentGroupStats, turns int) (UsageMetrics, UsageMetrics, bool) {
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
	return coord, dev, coord.ACPTurns+dev.ACPTurns == turns
}

func countReturnTransitions(transitions []CardTransition) int {
	n := 0
	for _, tr := range transitions {
		if tr.Action != "" {
			if tr.Action == domain.CardTransitionActionRework && domain.CardReviewStage(tr.From) {
				n++
			}
			continue
		}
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

// Only annotations of the selected snapshot apply. In case of disagreement
// the exported state is authoritative, regardless of manifest loading order.
func (s *analysisState) snapshotOutcome(primary *RequestMetricsReport, arts []LoadedArtifact) string {
	hint := ""
	for _, a := range arts {
		if !sameWindowBounds(primary.Window, a.Request.Window) || compareInstants(primary.Window.AsOf, a.Request.Window.AsOf) != 0 {
			continue
		}
		h := normalizeOutcome(a.OutcomeHint)
		if a.conflictingHints || (h != "" && hint != "" && h != hint) {
			s.warnings = append(s.warnings, Warning{Code: "conflicting_outcome_hints", Scope: primary.RequestID, Message: "Манифесты указывают разные исходы одного снимка. Использовано состояние из отчёта."})
			return deriveRequestOutcome(primary, "")
		}
		if h != "" {
			hint = h
		}
	}
	return deriveRequestOutcome(primary, hint)
}

func deriveRequestOutcome(rep *RequestMetricsReport, hint string) string {
	if rep.Flow.State == domain.RequestClosedExternal || rep.Flow.State == domain.RequestPlanRejected {
		return rep.Flow.State
	}
	if hint != "" {
		return normalizeOutcome(hint)
	}
	if isHistoricalWindow(rep.Window) {
		return normalizeHistoricalState(rep.Flow.State)
	}
	if rep.Flow.State == "done" {
		return "закрыт"
	}
	if blocked := parseLiveBlockedRequests(rep.Live); blocked != nil && *blocked > 0 {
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
	s.aggregateRequestsAndRoles(report)
	s.aggregateModels(report)
	s.aggregateStages(report)
	s.aggregateCohortComparison(report)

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
		UsageSourceScope:     s.usageSourceScope,
		MixedWindows:         detectMixedWindows(report.Requests),
		ScopesNotDoubleCount: s.notDouble,
	}
	if report.Scope.MixedWindows {
		report.Warnings = append(report.Warnings, Warning{
			Code:    "mixed_windows",
			Scope:   "requests",
			Message: "Для запросов или карточек использованы разные отчётные окна [from, to). Учитывайте границы периодов при сравнении.",
		})
	}
}

func detectMixedWindows(requests []RequestAnalysis) bool {
	var first *MetricsWindow
	for i := range requests {
		if requests[i].Window == nil && requests[i].SourceKind == "stats_task_only" {
			return true
		}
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

func accumulateRequestReviewTotals(r RequestAnalysis, tot *AggregateTotals, revAgg *AggregateReviewView, roundsSum *int, execSum, wallSum *int64) {
	if r.Reviews.RoundsKnown {
		*roundsSum += intPtrVal(r.Reviews.RoundsRecorded)
		tot.RevmuxRoundsKnown++
		revAgg.RequestsWithRoundCount++
		if !r.Reviews.RoundsComplete {
			revAgg.IncompleteRequests++
		}
	}
	revAgg.DetailedRoundCount += len(r.Reviews.DetailedRounds)
	if !r.Reviews.DetailsComplete {
		revAgg.DetailsComplete = false
	}
	if len(r.Reviews.DetailedRounds) == 0 {
		return
	}
	revAgg.RequestsWithDetail++
	revAgg.Observed.PassedRounds += r.Reviews.Observed.PassedRounds
	revAgg.Observed.FailedRounds += r.Reviews.Observed.FailedRounds
	revAgg.Observed.DegradedRounds += r.Reviews.Observed.DegradedRounds
	revAgg.Observed.ErrorOrInterrupted += r.Reviews.Observed.ErrorOrInterrupted
	revAgg.Observed.RetryRounds += r.Reviews.Observed.RetryRounds
	revAgg.Observed.TotalGatingFindings += r.Reviews.Observed.TotalGatingFindings
	revAgg.KnownExecDurationCnt += r.Reviews.KnownExecDurationCnt
	revAgg.KnownWallDurationCnt += r.Reviews.KnownWallDurationCnt
	if r.Reviews.TotalExecDurationMS != nil {
		*execSum += *r.Reviews.TotalExecDurationMS
	}
	if r.Reviews.TotalWallDurationMS != nil {
		*wallSum += *r.Reviews.TotalWallDurationMS
	}
}

type requestRollupAcc struct {
	coordClaims, devClaims               *int
	coordClaimRequests, devClaimRequests int
	tot                                  AggregateTotals
	revAgg                               AggregateReviewView
	totalUsage                           UsageMetrics
	coordUsage                           UsageMetrics
	devUsage                             UsageMetrics
	aggEffort                            RoleEffortSummary
	coordEffort                          EffortMetric
	devEffort                            EffortMetric
	aggWaits                             WaitMetric
	aggRel                               ReliabilityMetrics
	hasEffort                            bool
	hasCoordEffort                       bool
	hasDevEffort                         bool
	hasWaits                             bool
	hasRel                               bool
	hasRequestMetrics                    bool
	usageKnownRequests                   int
	coordKnownRequests                   int
	devKnownRequests                     int
	taskOnlyRequests                     int
	cardReturnsIncomplete                int
	roundsSum                            int
	returnsSum                           int
	execSum                              int64
	wallSum                              int64
}

func (acc *requestRollupAcc) addRequestEffort(r RequestAnalysis) {
	if r.Effort != nil {
		acc.aggEffort = mergeRoleEffort(acc.aggEffort, *r.Effort, false)
		acc.hasEffort = true
		acc.coordEffort = mergeEffort(acc.coordEffort, r.Effort.Coordinator, false)
		acc.hasCoordEffort = true
		acc.devEffort = mergeEffort(acc.devEffort, r.Effort.Developer, false)
		acc.hasDevEffort = true
		return
	}
	if r.Coordinator.Effort != nil {
		acc.coordEffort = mergeEffort(acc.coordEffort, *r.Coordinator.Effort, false)
		acc.hasCoordEffort = true
	}
	if r.Developer.Effort != nil {
		acc.devEffort = mergeEffort(acc.devEffort, *r.Developer.Effort, false)
		acc.hasDevEffort = true
	}
}

func (acc *requestRollupAcc) addRequest(r RequestAnalysis) {
	if r.UsageKnown {
		acc.hasRequestMetrics = true
		if r.Coordinator.ACPTurns != nil {
			acc.coordClaimRequests++
			acc.coordClaims = addOptIntPtr(acc.coordClaims, r.Coordinator.ACPTurns)
		}
		if r.Developer.ACPTurns != nil {
			acc.devClaimRequests++
			acc.devClaims = addOptIntPtr(acc.devClaims, r.Developer.ACPTurns)
		}
		acc.usageKnownRequests++
		acc.totalUsage = mergeUsage(acc.totalUsage, usageOrEmpty(r.Usage))
	}
	if r.Coordinator.UsageKnown {
		acc.coordKnownRequests++
		acc.coordUsage = mergeUsage(acc.coordUsage, usageOrEmpty(r.Coordinator.Usage))
	}
	if r.Developer.UsageKnown {
		acc.devKnownRequests++
		acc.devUsage = mergeUsage(acc.devUsage, usageOrEmpty(r.Developer.Usage))
	}
	if r.SourceKind == "stats_task_only" {
		acc.taskOnlyRequests++
	}
	switch r.Outcome {
	case "закрыт":
		acc.tot.ClosedRequests++
	case "блокировка":
		acc.tot.BlockedRequests++
	default:
		acc.tot.OtherRequests++
	}
	accumulateRequestReviewTotals(r, &acc.tot, &acc.revAgg, &acc.roundsSum, &acc.execSum, &acc.wallSum)
	if r.CardReturns != nil {
		acc.returnsSum += *r.CardReturns
		acc.tot.CardReturnsKnown++
		if !r.CardReturnsComplete {
			acc.cardReturnsIncomplete++
		}
	}
	acc.addRequestEffort(r)
	if r.Waits != nil {
		acc.aggWaits = mergeWaitSum(acc.aggWaits, *r.Waits)
		acc.hasWaits = true
	}
	if r.Reliability != nil {
		acc.aggRel = mergeReliability(acc.aggRel, *r.Reliability)
		acc.hasRel = true
	}
}

func (acc *requestRollupAcc) finalizeReviewAndReturnTotals(reqCount int) {
	if acc.tot.RevmuxRoundsKnown > 0 {
		acc.tot.RevmuxRounds = intPtr(acc.roundsSum)
		acc.revAgg.TotalRounds = intPtr(acc.roundsSum)
	}
	if acc.tot.CardReturnsKnown > 0 {
		acc.tot.CardReturns = intPtr(acc.returnsSum)
		acc.tot.CardReturnsIncomplete = acc.cardReturnsIncomplete
		if reqCount > 0 && acc.tot.CardReturnsKnown == reqCount && acc.cardReturnsIncomplete == 0 {
			acc.tot.CardReturnsComplete = true
		}
	}
	if reqCount > 0 && acc.revAgg.RequestsWithRoundCount == reqCount && acc.revAgg.IncompleteRequests == 0 {
		acc.revAgg.RoundsComplete = true
		acc.tot.RevmuxRoundsComplete = true
	}
	if acc.revAgg.DetailsComplete {
		acc.revAgg.ReviewOutcomeTotals = acc.revAgg.Observed.totals()
	}
	if acc.revAgg.KnownExecDurationCnt > 0 {
		acc.revAgg.TotalExecDurationMS = &acc.execSum
	}
	if acc.revAgg.KnownWallDurationCnt > 0 {
		acc.revAgg.TotalWallDurationMS = &acc.wallSum
	}
}

func (s *analysisState) aggregateRequestsAndRoles(report *AnalysisReport) {
	acc := requestRollupAcc{
		tot: AggregateTotals{
			Requests:         len(report.Requests),
			RevmuxTokensNote: revmuxExclusionNote,
		},
		revAgg: AggregateReviewView{
			DetailsComplete:  len(report.Requests) > 0,
			RevmuxTokensNote: revmuxExclusionNote,
		},
		totalUsage: emptyUsage(0),
		coordUsage: emptyUsage(0),
		devUsage:   emptyUsage(0),
	}
	for _, r := range report.Requests {
		acc.addRequest(r)
	}
	acc.finalizeReviewAndReturnTotals(len(report.Requests))

	fallbackRolesKnown := false
	if acc.hasRequestMetrics {
		if acc.taskOnlyRequests == acc.usageKnownRequests {
			s.usageSourceScope = "task_only"
		} else {
			s.usageSourceScope = "requests"
		}
		acc.tot.UsageKnown = true
		acc.tot.UsageKnownRequests = acc.usageKnownRequests
		acc.tot.CoordinatorScopeMissing = acc.taskOnlyRequests
		acc.tot.UsageComplete = len(report.Requests) > 0 && acc.usageKnownRequests == len(report.Requests) && acc.taskOnlyRequests == 0 && !acc.aggRel.OutcomesIncomplete
		acc.tot.Usage = usagePtr(acc.totalUsage)
		acc.tot.ACPTurns = intPtr(acc.totalUsage.ACPTurns)
		if len(s.selectedProjects) > 0 {
			s.notDouble = append(s.notDouble, "Отчёты stats project не суммировались с отчётами stats request / сводками запросов.")
		}
		if len(s.agentReports) > 0 {
			s.notDouble = append(s.notDouble, "Срезы stats agents не суммировались с отчётами stats request / stats project.")
		}
	} else {
		if len(s.selectedProjects) > 0 && len(s.agentReports) > 0 {
			s.notDouble = append(s.notDouble, "Срезы stats agents не суммировались с отчётами stats project.")
		}
		fallbackRolesKnown = s.populateFallbackTotals(report, &acc.tot, &acc.coordUsage, &acc.devUsage, &acc.aggEffort, &acc.aggWaits, &acc.aggRel, &acc.hasEffort, &acc.hasWaits, &acc.hasRel)
		if acc.hasEffort {
			acc.coordEffort = acc.aggEffort.Coordinator
			acc.devEffort = acc.aggEffort.Developer
			acc.hasCoordEffort = true
			acc.hasDevEffort = true
		}
	}

	acc.tot.Derived = computeDerived(usageOrEmpty(acc.tot.Usage))
	if acc.hasEffort {
		if acc.taskOnlyRequests > 0 && acc.hasDevEffort {
			acc.aggEffort.Developer = acc.devEffort
			acc.aggEffort.Total = mergeEffort(acc.coordEffort, acc.devEffort, false)
		}
		acc.tot.Effort = &acc.aggEffort
	}
	if acc.hasWaits {
		acc.tot.Waits = &acc.aggWaits
	}
	if acc.hasRel {
		acc.tot.Reliability = &acc.aggRel
	}
	report.Totals = acc.tot
	report.ReviewSummary = acc.revAgg
	s.finalizeRoleBreakdowns(report, &acc, fallbackRolesKnown)
}

func (s *analysisState) finalizeRoleBreakdowns(report *AnalysisReport, acc *requestRollupAcc, fallbackRolesKnown bool) {
	if report.Totals.UnaggregatedReason != "" || !report.Totals.UsageKnown {
		report.Roles = []RoleBreakdown{}
		return
	}
	coordRel, devRel := splitReliabilityByRole(s.modelGroups)

	totalUsage := usageOrEmpty(report.Totals.Usage)
	reqCount := len(report.Requests)
	coordKnown := fallbackRolesKnown || acc.coordKnownRequests > 0
	devKnown := fallbackRolesKnown || acc.devKnownRequests > 0
	coordComplete := fallbackRolesKnown || (report.Totals.UsageComplete && reqCount > 0 && acc.coordKnownRequests == reqCount)
	devComplete := fallbackRolesKnown || (report.Totals.UsageComplete && reqCount > 0 && acc.devKnownRequests == reqCount)

	var coordEffPtr, devEffPtr *EffortMetric
	if acc.hasCoordEffort {
		ce := acc.coordEffort
		coordEffPtr = &ce
	}
	if acc.hasDevEffort {
		de := acc.devEffort
		devEffPtr = &de
	}

	coordRole := buildRoleBreakdown("coordinator", coordKnown, acc.coordKnownRequests, coordComplete, acc.coordUsage, totalUsage, coordEffPtr, coordRel)
	devRole := buildRoleBreakdown("developer", devKnown, acc.devKnownRequests, devComplete, acc.devUsage, totalUsage, devEffPtr, devRel)

	if acc.hasRequestMetrics {
		coordRole.ClaimsKnownRequests = acc.coordClaimRequests
		devRole.ClaimsKnownRequests = acc.devClaimRequests
		coordRole.ACPTurns = acc.coordClaims
		devRole.ACPTurns = acc.devClaims
	} else if !coordKnown && !devKnown && acc.hasEffort && acc.coordEffort.ClaimedTurns+acc.devEffort.ClaimedTurns == totalUsage.ACPTurns {
		coordRole.ACPTurns = intPtr(acc.coordEffort.ClaimedTurns)
		devRole.ACPTurns = intPtr(acc.devEffort.ClaimedTurns)
	}
	if acc.taskOnlyRequests > 0 {
		if acc.taskOnlyRequests == acc.usageKnownRequests {
			coordRole.Note = "Область координатора отсутствует: переданы только отчёты stats task (уровень карточек разработчика)."
			devRole.Note = "Доли ролей не рассчитываются: область координатора отсутствует (переданы только отчёты stats task)."
		} else {
			coordRole.Note = fmt.Sprintf("Расход известен по %d из %d запросов. Для %d запросов переданы только отчёты stats task без области координатора. Доли ролей не рассчитываются.", acc.coordKnownRequests, reqCount, acc.taskOnlyRequests)
			devRole.Note = fmt.Sprintf("Доли ролей не рассчитываются: для %d из %d запросов переданы только отчёты stats task без области координатора.", acc.taskOnlyRequests, reqCount)
		}
	}
	report.Roles = []RoleBreakdown{coordRole, devRole}
}

func (s *analysisState) populateFallbackTotals(
	report *AnalysisReport,
	tot *AggregateTotals,
	coordUsage, devUsage *UsageMetrics,
	aggEffort *RoleEffortSummary,
	aggWaits *WaitMetric,
	aggRel *ReliabilityMetrics,
	hasEffort, hasWaits, hasRel *bool,
) bool {
	if len(s.selectedProjects) > 0 {
		s.usageSourceScope = "project_fallback"
		if len(report.Requests) > 0 {
			s.notDouble = append(s.notDouble, "В запросах присутствует только история ревью без stats request; источником метрик usage/effort/roles/models выступает stats project, а история ревью агрегирована отдельно.")
		}
		merged := emptyUsage(0)
		covered := true
		for _, p := range s.selectedProjects {
			merged = mergeUsage(merged, p.Usage)
			*aggEffort = mergeRoleEffort(*aggEffort, p.Effort, false)
			*aggWaits = mergeWaitSum(*aggWaits, p.Waits.PerRequestTotals)
			*aggRel = mergeReliability(*aggRel, p.Reliability)
			*hasEffort, *hasWaits, *hasRel = true, true, true
			cu, du, ok := splitUsageByRole(p.Agents, p.Usage.ACPTurns)
			covered = covered && ok
			*coordUsage = mergeUsage(*coordUsage, cu)
			*devUsage = mergeUsage(*devUsage, du)
			s.addScopeModels(p.Agents)
		}
		tot.Usage = usagePtr(merged)
		tot.UsageKnown = true
		tot.UsageComplete = len(report.Requests) == 0
		tot.ACPTurns = intPtr(merged.ACPTurns)
		return covered
	}
	if len(report.AgentSlices) == 1 {
		s.usageSourceScope = "agent_slice_fallback"
		if len(report.Requests) > 0 {
			s.notDouble = append(s.notDouble, "В запросах присутствует только история ревью без stats request; источником метрик usage/effort/roles/models выступает одиночный срез stats agents, а история ревью агрегирована отдельно.")
		}
		a := report.AgentSlices[0]
		merged := mergeUsage(emptyUsage(0), a.Totals.Usage)
		aggEffort.Total = a.Totals.Effort
		for _, group := range a.Groups {
			switch group.Key.Role {
			case "coordinator":
				aggEffort.Coordinator = mergeEffort(aggEffort.Coordinator, group.Effort, false)
			case "developer":
				aggEffort.Developer = mergeEffort(aggEffort.Developer, group.Effort, false)
			}
		}
		*hasEffort = true
		*aggRel = mergeReliability(*aggRel, a.Totals.Reliability)
		*hasRel = true
		cu, du, covered := splitUsageByRole(a.Groups, a.Totals.Usage.ACPTurns)
		*coordUsage = mergeUsage(*coordUsage, cu)
		*devUsage = mergeUsage(*devUsage, du)
		s.addScopeModels(a.Groups)
		tot.Usage = usagePtr(merged)
		tot.UsageKnown = true
		tot.UsageComplete = len(report.Requests) == 0
		tot.ACPTurns = intPtr(merged.ACPTurns)
		return covered
	}
	if len(report.AgentSlices) > 1 {
		s.usageSourceScope = "unmergeable_agent_slices"
		reason := fmt.Sprintf("Передано %d самостоятельных отчётов stats agents без идентичности фильтров (project/request/card/role/adapter/profile/model); независимость срезов не доказана, поэтому общий итог и суммарные разбивки по ролям и моделям не строятся — каждый срез показан отдельно.", len(report.AgentSlices))
		tot.UnaggregatedReason = reason
		s.warnings = append(s.warnings, Warning{
			Code:    "unmergeable_agent_slices",
			Scope:   "stats_agents",
			Message: reason,
		})
		s.notDouble = append(s.notDouble, reason)
		return false
	}
	if len(report.Requests) > 0 {
		s.usageSourceScope = "reviews_only"
	}
	return false
}

func splitReliabilityByRole(contributions []modelContribution) (*ReliabilityMetrics, *ReliabilityMetrics) {
	if len(contributions) == 0 {
		return nil, nil
	}
	var c, d ReliabilityMetrics
	hasC, hasD := false, false
	for _, item := range contributions {
		g := item.group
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

func buildRoleBreakdown(role string, known bool, knownReqs int, complete bool, roleUsage, totalUsage UsageMetrics, eff *EffortMetric, rel *ReliabilityMetrics) RoleBreakdown {
	if !known {
		return RoleBreakdown{
			Role:          role,
			Effort:        eff,
			Reliability:   rel,
			UsageKnown:    false,
			UsageComplete: false,
			ACPTurns:      nil,
			Usage:         nil,
			Derived:       computeDerived(emptyUsage(0)),
		}
	}
	var turnShare, tokenShare *float64
	if complete && totalUsage.ACPTurns > 0 {
		tokenShare = roleShareRatio(roleUsage.TotalTokens, totalUsage.TotalTokens)
		v := float64(roleUsage.ACPTurns) / float64(totalUsage.ACPTurns)
		turnShare = &v
	}
	return RoleBreakdown{
		Role:               role,
		UsageKnown:         true,
		UsageKnownRequests: knownReqs,
		UsageComplete:      complete,
		ACPTurns:           intPtr(roleUsage.ACPTurns),
		TurnShare:          turnShare,
		TotalTokensShare:   tokenShare,
		Usage:              usagePtr(roleUsage),
		Derived:            computeDerived(roleUsage),
		Effort:             eff,
		Reliability:        rel,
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
	if report.Totals.UnaggregatedReason != "" {
		report.ModelsNote = report.Totals.UnaggregatedReason
		return
	}
	if len(s.modelGroups) == 0 {
		report.ModelsNote = "В переданных данных нет группировки по моделям, адаптерам и профилям (раздел agents отсутствует)."
		return
	}
	agg := make(map[modelKey]*modelAggregate)
	keys := make([]modelKey, 0)
	modelRoles := make(map[string]map[string]bool)
	roleModels := make(map[string]map[string]bool)
	// roleGroups holds, per request and role, the distinct groups that ran there.
	roleGroups := make(map[string]map[string]map[modelKey]bool)

	for _, c := range s.modelGroups {
		g := c.group
		k := modelKeyOf(g.Key)
		item, ok := agg[k]
		if !ok {
			item = &modelAggregate{
				breakdown: &ModelBreakdown{
					Role:            k.role,
					Adapter:         k.adapter,
					ProfileKey:      k.profile,
					ConfiguredModel: k.model,
					ConfiguredLevel: k.level,
					Usage:           emptyUsage(0),
				},
				requests: make(map[string]bool),
			}
			// The counters of the group's own turns are known only while
			// every merged group exported them; the first one decides the start.
			item.reliabilityExported = g.ReliabilityExported
			agg[k] = item
			keys = append(keys, k)
		}
		item.breakdown.Usage = mergeUsage(item.breakdown.Usage, g.Usage)
		item.breakdown.Effort = mergeGroupEffort(item.breakdown.Effort, g.Effort, false)
		item.breakdown.Reliability = mergeReliability(item.breakdown.Reliability, g.Reliability)
		item.reliabilityExported = item.reliabilityExported && g.ReliabilityExported

		if c.requestKey != "" {
			item.addRequest(c.requestKey, c.linkage)
			noteRoleGroup(roleGroups, c.requestKey, k)
		}
		if k.model != "unknown" && k.role != "" {
			if modelRoles[k.model] == nil {
				modelRoles[k.model] = make(map[string]bool)
			}
			modelRoles[k.model][k.role] = true
			if roleModels[k.role] == nil {
				roleModels[k.role] = make(map[string]bool)
			}
			roleModels[k.role][k.model] = true
		}
	}

	sort.Slice(keys, func(i, j int) bool { return lessModelKey(keys[i], keys[j]) })

	byKey := make(map[string]*RequestAnalysis, len(report.Requests))
	for i := range report.Requests {
		byKey[report.Requests[i].Key] = &report.Requests[i]
	}
	for _, k := range keys {
		item := agg[k]
		m := item.breakdown
		m.ReliabilityExported = item.reliabilityExported
		m.Derived = computeDerived(m.Usage)
		m.TotalComposition = totalComposition(m.Usage)
		m.Requests = modelRequestOutcomes(k, item.requests, item.linkage, roleGroups, byKey)
		report.Models = append(report.Models, *m)
	}

	if isBijectiveModelRoleConfounding(modelRoles, roleModels) {
		report.ModelsConfounded = true
		report.ModelsNote = "Внимание: разные модели использовались строго в разных ролях при взаимно однозначном соответствии (роль и модель полностью смешаны). Сравнение моделей с разными ролями не доказывает превосходство одной модели над другой."
	} else {
		report.ModelsNote = "Сравнение моделей корректно только внутри сопоставимых ролей и сопоставимого объёма задач; модели из разных ролей напрямую несопоставимы."
	}
}

func isBijectiveModelRoleConfounding(modelRoles, roleModels map[string]map[string]bool) bool {
	if len(roleModels) < 2 || len(modelRoles) < 2 || len(roleModels) != len(modelRoles) {
		return false
	}
	for _, roles := range modelRoles {
		if len(roles) != 1 {
			return false
		}
	}
	for _, models := range roleModels {
		if len(models) != 1 {
			return false
		}
	}
	return true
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

func classifyRequestCohort(r RequestAnalysis) string {
	if !r.UsageKnown || !r.UsageComplete {
		return "missing_usage"
	}
	if r.Reviews.RoundsKnown && !r.Reviews.RoundsComplete {
		return "incomplete_reviews"
	}
	switch {
	case r.Outcome == "закрыт" && r.Reviews.RoundsKnown && r.Reviews.RoundsComplete && intPtrVal(r.Reviews.RoundsRecorded) == 1:
		return "closed1"
	case r.Outcome == "блокировка" || (r.Reviews.RoundsKnown && r.Reviews.RoundsComplete && intPtrVal(r.Reviews.RoundsRecorded) > 1):
		return "blocked_multi"
	default:
		return "other"
	}
}

func (s *analysisState) aggregateCohortComparison(report *AnalysisReport) {
	if len(report.Requests) < 2 {
		return
	}
	var closed1, blockedMulti, other []RequestAnalysis
	excludedIncomplete := 0
	excludedMissingUsage := 0
	for _, r := range report.Requests {
		switch classifyRequestCohort(r) {
		case "missing_usage":
			excludedMissingUsage++
		case "incomplete_reviews":
			excludedIncomplete++
		case "closed1":
			closed1 = append(closed1, r)
		case "blocked_multi":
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
		caveat += fmt.Sprintf(" Исключено из когорт по числу раундов: %d запрос(а/ов) с неполной историей ревью (next_after>0, отдельные review detail или пропуски номеров раундов).", excludedIncomplete)
	}
	if excludedMissingUsage > 0 {
		caveat += fmt.Sprintf(" Исключено из когорт из-за отсутствия полных метрик usage: %d запрос(а/ов).", excludedMissingUsage)
	}
	if !report.Totals.UsageComplete {
		caveat += " Доли когорт от всей выборки (turn_share, total_tokens_share) не рассчитываются, так как часть запросов выборки не имеет полных метрик usage."
	}
	grandTotal := usageOrEmpty(report.Totals.Usage)
	totalsComplete := report.Totals.UsageComplete
	comp := &CohortComparison{
		SingleRoundClosed:         buildCohortStats("Закрыты за 1 раунд revmux", closed1, grandTotal, totalsComplete),
		MultiRoundBlocked:         buildCohortStats("Многораундовые / блокировка", blockedMulti, grandTotal, totalsComplete),
		ExcludedIncompleteReviews: excludedIncomplete,
		ExcludedMissingUsage:      excludedMissingUsage,
		Caveat:                    caveat,
	}
	if len(other) > 0 {
		os := buildCohortStats("Прочие запросы", other, grandTotal, totalsComplete)
		comp.Other = &os
	}
	report.CohortCompare = comp
}

func buildCohortStats(name string, reqs []RequestAnalysis, grandTotal UsageMetrics, totalsComplete bool) CohortStats {
	cs := CohortStats{
		Name:        name,
		Requests:    len(reqs),
		TotalTokens: emptyCounter(0),
	}
	coordUsage := emptyUsage(0)
	devUsage := emptyUsage(0)
	roundsSum, roundsKnown, roundsIncomplete := 0, 0, 0
	returnsSum, returnsKnown, returnsIncomplete := 0, 0, 0
	for _, r := range reqs {
		ru := usageOrEmpty(r.Usage)
		cs.ACPTurns += ru.ACPTurns
		if r.Reviews.RoundsKnown {
			roundsSum += intPtrVal(r.Reviews.RoundsRecorded)
			roundsKnown++
			if !r.Reviews.RoundsComplete {
				roundsIncomplete++
			}
		}
		if r.CardReturns != nil {
			returnsSum += *r.CardReturns
			returnsKnown++
			if !r.CardReturnsComplete {
				returnsIncomplete++
			}
		}
		cs.TotalTokens = mergeCounter(cs.TotalTokens, ru.TotalTokens)
		if r.Coordinator.UsageKnown && r.Coordinator.Usage != nil {
			cs.CoordUsageKnownRequests++
			coordUsage = mergeUsage(coordUsage, usageOrEmpty(r.Coordinator.Usage))
		}
		if r.Developer.UsageKnown && r.Developer.Usage != nil {
			cs.DevUsageKnownRequests++
			devUsage = mergeUsage(devUsage, usageOrEmpty(r.Developer.Usage))
		}
	}
	if roundsKnown > 0 {
		cs.RevmuxRounds = intPtr(roundsSum)
		cs.RevmuxRoundsKnown = roundsKnown
		cs.RevmuxRoundsComplete = roundsKnown == len(reqs) && roundsIncomplete == 0
	}
	if returnsKnown > 0 {
		cs.CardReturns = intPtr(returnsSum)
		cs.CardReturnsKnown = returnsKnown
		cs.CardReturnsComplete = returnsKnown == len(reqs) && returnsIncomplete == 0
	}
	if totalsComplete {
		if grandTotal.ACPTurns > 0 {
			cs.TurnShare = float64Ptr(float64(cs.ACPTurns) / float64(grandTotal.ACPTurns))
		}
		cs.TotalTokensShare = roleShareRatio(cs.TotalTokens, grandTotal.TotalTokens)
	}
	if hasCompleteCounter(cs.TotalTokens) && cs.Requests > 0 {
		cs.AvgTokensPerReq = float64Ptr(float64(*cs.TotalTokens.Total) / float64(cs.Requests))
	}
	cs.CoordAvgPerTurn = cohortRoleAverage(coordUsage, cs.CoordUsageKnownRequests, cs.Requests)
	cs.DevAvgPerTurn = cohortRoleAverage(devUsage, cs.DevUsageKnownRequests, cs.Requests)
	return cs
}

func cohortRoleAverage(u UsageMetrics, known, requests int) *float64 {
	if known != requests || !hasCompleteCounter(u.TotalTokens) || u.TotalTokens.ReportedTurns != u.ACPTurns {
		return nil
	}
	return computeDerived(u).AvgTotalTokensPerTurn
}
