package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

const statusUsageText = `Использование: artel status [--all] [--closed recent|all] [--json] [--root PATH] [--endpoint URL] [--token-file PATH]

Показывает краткую сводку задач с короткими номерами #N.
Внутри привязанного Git-репозитория по умолчанию фильтрует по текущему проекту; --all показывает все проекты.`

func statusCmd(args []string, out, errOut io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, statusUsageText)
		return 0
	}
	fs := flag.NewFlagSet("artel status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	showAll := fs.Bool("all", false, "show tasks across all projects")
	asJSON := fs.Bool("json", false, "JSON output")
	closed := fs.String("closed", store.ClosedFilterRecent, "closed filter: recent (or 7d) or all")
	root := fs.String("root", "", "git repository directory")
	endpoint := fs.String("endpoint", strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")), "local daemon URL")
	tokenFile := fs.String("token-file", strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")), "owner token file")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(errOut, "artel status: некорректные аргументы (используйте artel status --help)")
		return 2
	}
	closedVal := strings.TrimSpace(*closed)
	if closedVal == "7d" {
		closedVal = store.ClosedFilterRecent
	}
	if closedVal != store.ClosedFilterRecent && closedVal != store.ClosedFilterAll {
		_, _ = fmt.Fprintln(errOut, "artel status: --closed должен быть recent (7d) или all")
		return 2
	}
	if *endpoint != "" && local.Endpoint(*endpoint) != nil {
		_, _ = fmt.Fprintln(errOut, "artel status: некорректный --endpoint")
		return 2
	}

	ctx := context.Background()
	client, state, err := probeDaemon(ctx, *endpoint, *tokenFile)
	if state != daemonReady {
		_, _ = fmt.Fprintf(errOut, "artel status: %v\n", err)
		return 1
	}
	defer client.close()

	q := url.Values{}
	q.Set("closed", closedVal)
	scopeLabel, scopeErr := resolveStatusProjectScope(ctx, client, *showAll, *root, q)
	if scopeErr != nil {
		_, _ = fmt.Fprintf(errOut, "artel status: %v\n", scopeErr)
		return 1
	}

	report, err := fetchAllKanbanStatusPages(ctx, client, q)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel status: %v\n", err)
		return 1
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return 1
		}
		return 0
	}
	return printStatusTextWithConn(out, report, scopeLabel, closedVal, *endpoint, *tokenFile)
}

func resolveStatusProjectScope(ctx context.Context, client *artelClient, showAll bool, explicitRoot string, q url.Values) (string, error) {
	if showAll {
		return "все проекты", nil
	}
	dir := explicitRoot
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if dir == "" {
		return "все проекты", nil
	}
	gitInfo, gErr := inspectLocalGitRepo(ctx, dir)
	if gErr != nil {
		if explicitRoot != "" {
			return "", fmt.Errorf("--root %q: %w", explicitRoot, gErr)
		}
		return "все проекты", nil
	}
	projects, pErr := client.listProjects(ctx)
	if pErr != nil {
		return "", fmt.Errorf("не удалось загрузить список проектов: %w", pErr)
	}
	if proj, ok := findProjectByRoot(projects, gitInfo.root); ok {
		q.Set("project_id", proj.ID)
		return proj.Name, nil
	}
	if explicitRoot != "" {
		return "", fmt.Errorf("репозиторий %s не зарегистрирован в arteld", gitInfo.root)
	}
	return "все проекты", nil
}

func fetchAllKanbanStatusPages(ctx context.Context, client *artelClient, baseQuery url.Values) (store.KanbanTasksReport, error) {
	var combined store.KanbanTasksReport
	after := ""
	for pageIdx := range 10 {
		q := url.Values{}
		for k, vals := range baseQuery {
			q[k] = append([]string(nil), vals...)
		}
		if after != "" {
			q.Set("after", after)
		}
		var page store.KanbanTasksReport
		if err := client.getJSON(ctx, "/v1/kanban/tasks?"+q.Encode(), &page); err != nil {
			return store.KanbanTasksReport{}, err
		}
		if pageIdx == 0 {
			combined = page
		} else {
			combined.Tasks = mergeKanbanStatusTasks(combined.Tasks, page.Tasks)
			combined.Truncated = page.Truncated
			combined.NextAfter = page.NextAfter
		}
		if !page.Truncated || page.NextAfter == "" || page.NextAfter == after {
			combined.Truncated = false
			combined.NextAfter = ""
			break
		}
		after = page.NextAfter
	}
	return combined, nil
}

// mergeKanbanStatusTasks deduplicates across page snapshots by stable item ID,
// keeping the newer observation when a task transitions between open and closed
// tiers between paginated requests.
func mergeKanbanStatusTasks(existing, incoming []store.KanbanTaskItem) []store.KanbanTaskItem {
	idxByID := make(map[string]int, len(existing)+len(incoming))
	out := make([]store.KanbanTaskItem, 0, len(existing)+len(incoming))
	for _, it := range existing {
		idxByID[it.ID] = len(out)
		out = append(out, it)
	}
	for _, it := range incoming {
		if prevIdx, ok := idxByID[it.ID]; ok {
			out[prevIdx] = it
			continue
		}
		idxByID[it.ID] = len(out)
		out = append(out, it)
	}
	return out
}

type statusCardRow struct {
	shortID int64
	stage   string
	title   string
	stopMsg string
}

type statusRequestRow struct {
	requestID                string
	shortID                  int64
	projectName              string
	goal                     string
	protocolVersion          string
	requestState             string
	closedExternal           bool
	externalCompRecorded     bool
	externalCompRev          string
	hasAcceptedCard          bool
	hasUnacceptedCard        bool
	taskProgress             *domain.RequestTaskProgress
	stages                   []string
	cardCount                int
	cards                    []statusCardRow
	openQuestions            int
	planApproval             *domain.RequestPlanApproval
	activeReview             *store.OverviewReview
	latestReview             *store.OverviewReview
	hasActiveCandidateReview bool
	reviewBudget             *domain.KanbanReviewBudgetSummary
	requestBlocked           bool
	requestBlocker           *store.KanbanBlocker
	blockedTechOp            *domain.KanbanTechOpSummary
	directMode               bool
	responsibleRole          string
}

func aggregateStatusRequests(tasks []store.KanbanTaskItem, connSuffix string) []statusRequestRow {
	byReq := make(map[string]int, len(tasks))
	rows := make([]statusRequestRow, 0, len(tasks))
	for _, t := range tasks {
		idx, ok := byReq[t.RequestID]
		if !ok {
			idx = len(rows)
			byReq[t.RequestID] = idx
			rows = append(rows, statusRequestRow{
				requestID:            t.RequestID,
				shortID:              t.RequestShortID,
				projectName:          tui.SanitizeInline(t.ProjectName),
				goal:                 tui.SanitizeInline(t.RequestGoal),
				protocolVersion:      t.ProtocolVersion,
				requestState:         t.RequestState,
				closedExternal:       t.ClosedExternal || t.RequestState == domain.RequestClosedExternal,
				externalCompRecorded: t.ExternalCompletionRecorded,
				externalCompRev:      t.ExternalCompletionRevision,
				taskProgress:         t.RequestTaskProgress,
				directMode:           t.ExecutionMode == domain.ExecutionModeDirect,
				responsibleRole:      t.ResponsibleRole,
			})
		}
		r := &rows[idx]
		mergeStatusTaskIntoRequestRow(r, t, connSuffix)
	}
	return rows
}

func mergeStatusTaskIntoRequestRow(r *statusRequestRow, t store.KanbanTaskItem, connSuffix string) {
	st := statusStageLabelRU(t)
	mergeStatusTaskReviewAndBlockerState(r, t)
	if t.Kind == "card" {
		r.cardCount++
		if t.CardReviewStatus == domain.CardReviewStatusAccepted || (t.CardStage != nil && *t.CardStage == "done") {
			r.hasAcceptedCard = true
		} else {
			r.hasUnacceptedCard = true
		}
		if t.CardShortID > 0 {
			title := tui.SanitizeInline(t.Title)
			if title == "" && t.CardTitle != nil {
				title = tui.SanitizeInline(*t.CardTitle)
			}
			r.cards = append(r.cards, statusCardRow{
				shortID: t.CardShortID,
				stage:   st,
				title:   title,
				stopMsg: formatStatusCardStopHint(t, connSuffix),
			})
		}
	}
	if !slices.Contains(r.stages, st) {
		r.stages = append(r.stages, st)
	}
}

func mergeStatusTaskReviewAndBlockerState(r *statusRequestRow, t store.KanbanTaskItem) {
	if t.RequestTaskProgress != nil && r.taskProgress == nil {
		tp := *t.RequestTaskProgress
		r.taskProgress = &tp
	}
	if t.OpenQuestions > r.openQuestions {
		r.openQuestions = t.OpenQuestions
	}
	if t.PlanApproval != nil && r.planApproval == nil {
		r.planApproval = t.PlanApproval
	}
	if t.RequestBlocked {
		r.requestBlocked = true
	}
	if t.ClosedExternal || t.RequestState == domain.RequestClosedExternal {
		r.closedExternal = true
	}
	if t.ExternalCompletionRecorded {
		r.externalCompRecorded = true
		if t.ExternalCompletionRevision != "" {
			r.externalCompRev = t.ExternalCompletionRevision
		}
	}
	if t.RequestBlocker != nil && r.requestBlocker == nil {
		r.requestBlocker = t.RequestBlocker
	}
	if isActiveCandidateReviewTechOp(t.ActiveTechOp) {
		r.hasActiveCandidateReview = true
	}
	if domain.ProtocolUsesTaskResult(t.ProtocolVersion) {
		return
	}
	mergeStatusLegacyTaskReviewState(r, t)
}

func mergeStatusLegacyTaskReviewState(r *statusRequestRow, t store.KanbanTaskItem) {
	if t.ActiveReview != nil && r.activeReview == nil {
		ar := *t.ActiveReview
		r.activeReview = &ar
	}
	if t.LatestReview != nil && r.latestReview == nil {
		lr := *t.LatestReview
		r.latestReview = &lr
	}
	if t.ReviewBudget != nil && r.reviewBudget == nil {
		rb := *t.ReviewBudget
		r.reviewBudget = &rb
	}
	if t.Blocked != nil && r.requestBlocker == nil {
		r.requestBlocker = t.Blocked
	}
	if isStoppedTechOp(t.ActiveTechOp) && r.blockedTechOp == nil {
		r.blockedTechOp = t.ActiveTechOp
	}
}

func isStoppedTechOp(op *domain.KanbanTechOpSummary) bool {
	if op == nil {
		return false
	}
	switch op.Status {
	case domain.TechOpStatusUnavailable, domain.TechOpStatusFailed, domain.TechOpStatusInterrupted:
		return true
	default:
		return false
	}
}

func formatTechOpKindRU(kind domain.TechOpKind) string {
	switch kind {
	case domain.TechOpKindCandidateCheck:
		return "проверка кандидата"
	case domain.TechOpKindCandidateReview:
		return "ревью кандидата"
	default:
		return string(kind)
	}
}

func formatBlockerRoleRU(role string) string {
	switch role {
	case "coordinator":
		return "координатор"
	case "developer":
		return "разработчик"
	case "orchestrator":
		return "система"
	case "owner":
		return "владелец"
	default:
		return tui.SanitizeInline(role)
	}
}

func isUnambiguousACPExecutorBlock(b *store.KanbanBlocker) bool {
	if b == nil || b.BlockSource != domain.RequestBlockSourceACP {
		return false
	}
	// tech_ops records blocks with BlockSource=acp and BlockerKind=assignment_blocked
	// without an ACP turn failure; require explicit turn failure/outcome evidence
	// before suggesting artel retry --agent.
	if b.FailureKind != nil && *b.FailureKind != "" {
		return true
	}
	if b.Outcome != nil && *b.Outcome != "" && b.TurnPhase != nil && *b.TurnPhase != "" {
		return true
	}
	return false
}

func shouldPrioritizeTaskResultReviewBudgetHint(t store.KanbanTaskItem) bool {
	if !domain.ProtocolUsesTaskResult(t.ProtocolVersion) || t.CardID == nil || *t.CardID == "" || t.ReviewBudget == nil {
		return false
	}
	if t.ReviewBudget.RepeatStopActive {
		return true
	}
	return t.ReviewBudget.Exhausted &&
		isReviewBudgetMandatory(t.ReviewBudget) &&
		t.ActiveReview == nil &&
		!isActiveCandidateReviewTechOp(t.ActiveTechOp) &&
		!isLatestReviewPassedForCurrentCandidate(t)
}

func formatStatusCardStopHint(t store.KanbanTaskItem, connSuffix string) string {
	if shouldPrioritizeTaskResultReviewBudgetHint(t) {
		return formatTaskResultCardReviewBudgetHint(t, *t.CardID, connSuffix)
	}
	if isStoppedTechOp(t.ActiveTechOp) {
		codePart := ""
		if t.ActiveTechOp.ErrorCode != "" {
			codePart = ", " + tui.SanitizeInline(t.ActiveTechOp.ErrorCode)
		}
		return fmt.Sprintf("остановка: %s (%s%s) · диагностика: artelctl requests tech-ops list --request %s%s",
			formatTechOpKindRU(t.ActiveTechOp.Kind), t.ActiveTechOp.Status, codePart, t.RequestID, connSuffix)
	}
	if domain.ProtocolUsesTaskResult(t.ProtocolVersion) && t.CardID != nil && *t.CardID != "" {
		if hint := formatTaskResultCardStopHint(t, *t.CardID, connSuffix); hint != "" {
			return hint
		}
	}
	if t.Blocked == nil {
		return ""
	}
	if isUnambiguousACPExecutorBlock(t.Blocked) && t.Blocked.Role == "developer" && t.CardShortID > 0 {
		return fmt.Sprintf("ACP-блок (разработчик: %s) · смена исполнителя: artel retry %d --agent <профиль>%s",
			tui.SanitizeInline(t.Blocked.BlockerKind), t.CardShortID, connSuffix)
	}
	return ""
}

func isTaskResultAwaitingMRPublish(t store.KanbanTaskItem) bool {
	return domain.ProtocolUsesTaskResult(t.ProtocolVersion) &&
		t.CardResultState != nil &&
		t.CardResultState.AcceptanceState == domain.CardAcceptanceStateAccepted &&
		t.CardResultState.DeliveryTarget == domain.DeliveryTargetMR &&
		t.CardResultState.PublicationState != domain.CardPublicationStatePublished
}

func isReviewBudgetMandatory(rb *domain.KanbanReviewBudgetSummary) bool {
	return rb != nil && (rb.ReviewRequired == nil || *rb.ReviewRequired)
}

func isLatestReviewPassedForCurrentCandidate(t store.KanbanTaskItem) bool {
	if t.ReviewBudget != nil && t.ReviewBudget.CurrentCandidatePassed != nil {
		return *t.ReviewBudget.CurrentCandidatePassed
	}
	if t.LatestReview == nil || t.LatestReview.State != domain.RequestReviewPassed {
		return false
	}
	if domain.ProtocolUsesTaskResult(t.ProtocolVersion) &&
		t.LatestReview.Revision != "" && t.CardRevision != "" &&
		t.LatestReview.Revision != t.CardRevision {
		return false
	}
	return true
}

func formatTaskResultCardReviewBudgetHint(t store.KanbanTaskItem, cardID, connSuffix string) string {
	rb := t.ReviewBudget
	if rb == nil {
		return ""
	}
	if rb.RepeatStopActive {
		cause := tui.Truncate(tui.SanitizeInline(rb.RepeatStopCause), 120)
		if cause == "" {
			cause = "повтор замечания"
		}
		rem := max(0, rb.EffectiveMaxRounds-rb.ConsumedRounds)
		return fmt.Sprintf("остановка ревью задачи #%d (%d/%d · осталось раундов: %d · повтор причины: %s) · не принята · адресат: владелец · artelctl requests review-budget --request %s --card %s%s (снятие: review-repeat-clear --strategy ...)",
			t.DisplayShortID(), rb.ConsumedRounds, rb.EffectiveMaxRounds, rem, cause, t.RequestID, cardID, connSuffix)
	}
	if rb.PauseMode == "" && (!rb.Exhausted || !isReviewBudgetMandatory(rb)) {
		return ""
	}
	if rb.PauseMode == "" && (t.ActiveReview != nil || isActiveCandidateReviewTechOp(t.ActiveTechOp) || isLatestReviewPassedForCurrentCandidate(t)) {
		return ""
	}
	state := "лимит исчерпан"
	switch rb.PauseMode {
	case domain.ReviewPauseModePaused:
		state = "на паузе"
	case domain.ReviewPauseModeLocalRework:
		state = "локальная доработка"
	}
	acceptNote := "не принята · адресат: владелец"
	if t.CardResultState != nil && t.CardResultState.AcceptanceState == domain.CardAcceptanceStateAccepted {
		acceptNote = "принято, ждёт решения по ревью · адресат: владелец"
	}
	return fmt.Sprintf("ревью задачи %d/%d · %s · осталось грантов: %d · бюджет: artelctl requests review-budget --request %s --card %s%s · %s",
		rb.ConsumedRounds, rb.EffectiveMaxRounds, state, rb.OwnerGrantsRemaining, t.RequestID, cardID, connSuffix, acceptNote)
}

func formatTaskResultCardStopHint(t store.KanbanTaskItem, cardID, connSuffix string) string {
	if t.ClosedExternal || domain.IsRequestClosed(t.RequestState) {
		return ""
	}
	if hint := formatTaskResultCardReviewBudgetHint(t, cardID, connSuffix); hint != "" {
		return hint
	}
	if t.ActiveReview != nil {
		return fmt.Sprintf("проверяется: ревью задачи #%d (r%d) · адресат: система", t.DisplayShortID(), t.ActiveReview.Round)
	}
	if isActiveCandidateReviewTechOp(t.ActiveTechOp) {
		return fmt.Sprintf("проверяется: ревью кандидата задачи #%d (a%d) · адресат: система", t.DisplayShortID(), t.ActiveTechOp.AttemptNo)
	}
	if t.ActiveAcceptanceChecks || t.StageDetail == "card_check" {
		return fmt.Sprintf("проверяется: приёмочные проверки задачи #%d · адресат: система", t.DisplayShortID())
	}
	if t.Blocked != nil && t.Blocked.BlockSource == domain.RequestBlockSourceReview {
		return fmt.Sprintf("остановка: ревью задачи (%s) · адресат: владелец · диагностика: artelctl requests reviews --request %s --card %s%s",
			tui.SanitizeInline(t.Blocked.BlockerKind), t.RequestID, cardID, connSuffix)
	}
	if isTaskResultAwaitingMRPublish(t) {
		addr := "владелец"
		if t.CardResultState.PublicationState == domain.CardPublicationStatePendingPublish || t.CardResultState.PublicationState == domain.CardPublicationStatePublishing {
			addr = "система"
		}
		return fmt.Sprintf("принято локально (v%d) · публикация MR: %s · адресат: %s",
			t.CardResultState.AcceptedResultVersion, tui.SanitizeInline(t.CardResultState.PublicationState), addr)
	}
	if t.WaitReason == "card_dependency" {
		if waiting := formatUnsatisfiedCardDependencies(t.CardDependencies); waiting != "" {
			return "ждёт зависимость: " + waiting
		}
	}
	return ""
}

func formatUnsatisfiedCardDependencies(deps []store.KanbanCardDependency) string {
	var waiting []string
	for _, dep := range deps {
		if dep.Satisfied {
			continue
		}
		if dep.CardShortID > 0 {
			waiting = append(waiting, fmt.Sprintf("#%d", dep.CardShortID))
		} else {
			waiting = append(waiting, tui.ShortID(dep.CardID))
		}
	}
	return strings.Join(waiting, ", ")
}

func formatStatusRequestStopHints(r statusRequestRow, connSuffix string) []string {
	if r.closedExternal || domain.IsRequestClosed(r.requestState) {
		return nil
	}
	var hints []string
	if r.externalCompRecorded {
		revShort := tui.ShortID(tui.SanitizeInline(r.externalCompRev))
		hints = append(hints, fmt.Sprintf("внешний результат записан (%s) · ждёт закрытия извне · адресат: владелец · artelctl requests close-external --request %s --revision %s (--block-event-id <EVT> | --expected-review-id <REV>) --reason \"<причина>\"%s",
			revShort, r.requestID, tui.SanitizeInline(r.externalCompRev), connSuffix))
	}
	if r.openQuestions > 0 {
		hints = append(hints, fmt.Sprintf("ждёт владельца: открытый вопрос (%d) · действие: artel --write%s (i/a) или artelctl requests decisions --request %s%s",
			r.openQuestions, connSuffix, r.requestID, connSuffix))
	}
	if r.planApproval != nil {
		switch r.planApproval.Status {
		case domain.PlanApprovalAwaitingApproval:
			hints = append(hints, fmt.Sprintf("ждёт владельца: согласование плана · действие: artel --write%s (i/a) или artelctl requests proposals --request %s%s",
				connSuffix, r.requestID, connSuffix))
		case domain.PlanApprovalResearchBlocked:
			hints = append(hints, fmt.Sprintf("остановка: исследование плана заблокировано · диагностика: artelctl requests proposals --request %s%s",
				r.requestID, connSuffix))
		}
	}
	if blkHint := formatStatusRequestBlockerHint(r, connSuffix); blkHint != "" {
		hints = append(hints, blkHint)
	}
	if rbHint := formatStatusReviewBudgetHint(r, connSuffix); rbHint != "" {
		hints = append(hints, rbHint)
	}
	return hints
}

func legacyAcceptedReviewPrefix(r statusRequestRow) string {
	if domain.ProtocolUsesTaskResult(r.protocolVersion) || !r.hasAcceptedCard || r.hasUnacceptedCard {
		return ""
	}
	if r.externalCompRecorded {
		return "принято, ждёт решения по ревью · "
	}
	return "принято, ждёт решения по ревью (при внешней сдаче нужна фиксация внешнего результата) · "
}

func formatStatusReviewBudgetHint(r statusRequestRow, connSuffix string) string {
	rb := r.reviewBudget
	if rb == nil || (!rb.Exhausted && rb.PauseMode == "") {
		return ""
	}
	if rb.PauseMode == "" {
		if r.activeReview != nil || r.hasActiveCandidateReview || (r.latestReview != nil && r.latestReview.State == domain.RequestReviewPassed) {
			return ""
		}
		// When an active review-limit block is already displayed above and no pause
		// mode is active, avoid repeating the same review-budget pointer twice.
		if r.requestBlocker != nil && r.requestBlocker.BlockSource == domain.RequestBlockSourceReview &&
			r.requestBlocker.StopReason != nil &&
			(strings.Contains(*r.requestBlocker.StopReason, "review round limit") || strings.Contains(*r.requestBlocker.StopReason, "review_round_limit_reached")) {
			return ""
		}
	}
	legacyAcceptedPrefix := legacyAcceptedReviewPrefix(r)
	switch rb.PauseMode {
	case domain.ReviewPauseModePaused:
		return fmt.Sprintf("%sревью %d/%d · на паузе · осталось грантов: %d · ждёт владельца · бюджет: artelctl requests review-budget --request %s%s",
			legacyAcceptedPrefix, rb.ConsumedRounds, rb.EffectiveMaxRounds, rb.OwnerGrantsRemaining, r.requestID, connSuffix)
	case domain.ReviewPauseModeLocalRework:
		return fmt.Sprintf("%sревью %d/%d · локальная доработка · осталось грантов: %d · бюджет: artelctl requests review-budget --request %s%s · адресат: владелец",
			legacyAcceptedPrefix, rb.ConsumedRounds, rb.EffectiveMaxRounds, rb.OwnerGrantsRemaining, r.requestID, connSuffix)
	default:
		return fmt.Sprintf("%sревью %d/%d · лимит исчерпан · осталось грантов: %d · бюджет и продолжение: artelctl requests review-budget --request %s%s · адресат: владелец",
			legacyAcceptedPrefix, rb.ConsumedRounds, rb.EffectiveMaxRounds, rb.OwnerGrantsRemaining, r.requestID, connSuffix)
	}
}

func formatStatusRequestBlockerHint(r statusRequestRow, connSuffix string) string {
	// Check stopped tech-ops BEFORE BlockSource=acp because tech-op blocks are
	// persisted with BlockSource=acp on the coordinator/card assignment.
	if r.blockedTechOp != nil {
		codePart := ""
		if r.blockedTechOp.ErrorCode != "" {
			codePart = ", " + tui.SanitizeInline(r.blockedTechOp.ErrorCode)
		}
		return fmt.Sprintf("остановка: %s (%s%s) · диагностика: artelctl requests tech-ops list --request %s%s",
			formatTechOpKindRU(r.blockedTechOp.Kind), r.blockedTechOp.Status, codePart, r.requestID, connSuffix)
	}
	if !r.requestBlocked && r.requestBlocker == nil {
		return ""
	}
	b := r.requestBlocker
	if b == nil {
		if r.responsibleRole != "" {
			return fmt.Sprintf("остановка (%s): запрос заблокирован · диагностика: artelctl requests show --request %s%s",
				formatBlockerRoleRU(r.responsibleRole), r.requestID, connSuffix)
		}
		return fmt.Sprintf("остановка: запрос заблокирован · диагностика: artelctl requests show --request %s%s", r.requestID, connSuffix)
	}
	switch b.BlockSource {
	case domain.RequestBlockSourceReview:
		reasonSuffix := ""
		limitReached := false
		if b.StopReason != nil {
			if sr := strings.TrimSpace(tui.SanitizeInline(*b.StopReason)); sr != "" {
				reasonSuffix = " — " + tui.Truncate(sr, 180)
				limitReached = strings.Contains(sr, "review round limit") || strings.Contains(sr, "review_round_limit_reached")
			}
		}
		if limitReached {
			return fmt.Sprintf("%sостановка: финальное ревью (%s)%s · бюджет и продолжение: artelctl requests review-budget --request %s%s (новая ревизия: review-continue) · адресат: владелец",
				legacyAcceptedReviewPrefix(r), tui.SanitizeInline(b.BlockerKind), reasonSuffix, r.requestID, connSuffix)
		}
		return fmt.Sprintf("%sостановка: финальное ревью (%s)%s · диагностика: artelctl requests reviews --request %s%s · адресат: владелец",
			legacyAcceptedReviewPrefix(r), tui.SanitizeInline(b.BlockerKind), reasonSuffix, r.requestID, connSuffix)
	case domain.RequestBlockSourceAcceptanceCheck:
		return fmt.Sprintf("остановка: приёмочные проверки (%s) · диагностика: artelctl requests checks --request %s%s",
			tui.SanitizeInline(b.BlockerKind), r.requestID, connSuffix)
	case domain.RequestBlockSourceACP:
		return formatStatusACPBlockerHint(r, b, connSuffix)
	default:
		return fmt.Sprintf("остановка (%s) · диагностика: artelctl requests show --request %s%s",
			tui.SanitizeInline(b.BlockerKind), r.requestID, connSuffix)
	}
}

func formatStatusACPBlockerHint(r statusRequestRow, b *store.KanbanBlocker, connSuffix string) string {
	roleLbl := formatBlockerRoleRU(b.Role)
	kind := tui.SanitizeInline(b.BlockerKind)
	if !isUnambiguousACPExecutorBlock(b) {
		return fmt.Sprintf("остановка (%s: %s) · диагностика: artelctl requests show --request %s%s",
			roleLbl, kind, r.requestID, connSuffix)
	}
	reqRef := r.requestID
	if r.shortID > 0 {
		reqRef = strconv.FormatInt(r.shortID, 10)
	}
	switch b.Role {
	case "coordinator":
		return fmt.Sprintf("ACP-блок (%s: %s) · смена исполнителя: artel retry %s --role coordinator --agent <профиль>%s",
			roleLbl, kind, reqRef, connSuffix)
	case "developer":
		if b.CardShortID > 0 {
			return fmt.Sprintf("ACP-блок (%s: %s) · смена исполнителя: artel retry %d --agent <профиль>%s",
				roleLbl, kind, b.CardShortID, connSuffix)
		}
		if r.directMode || r.cardCount <= 1 {
			return fmt.Sprintf("ACP-блок (%s: %s) · смена исполнителя: artel retry %s --agent <профиль>%s",
				roleLbl, kind, reqRef, connSuffix)
		}
		if b.CardID != nil && *b.CardID != "" {
			return fmt.Sprintf("ACP-блок (%s: %s) · смена исполнителя: artel retry %s --card %s --agent <профиль>%s",
				roleLbl, kind, reqRef, *b.CardID, connSuffix)
		}
	}
	return fmt.Sprintf("остановка (%s: %s) · диагностика: artelctl requests show --request %s%s",
		roleLbl, kind, r.requestID, connSuffix)
}

func printStatusText(out io.Writer, report store.KanbanTasksReport, scopeLabel, closed string) int {
	return printStatusTextWithConn(out, report, scopeLabel, closed, "", "")
}

func printStatusTextWithConn(out io.Writer, report store.KanbanTasksReport, scopeLabel, closed, endpoint, tokenFile string) int {
	connSuffix := formatConnFlagsSuffix(endpoint, tokenFile)
	closedLbl := "7д"
	if closed == store.ClosedFilterAll {
		closedLbl = "все"
	}
	rows := aggregateStatusRequests(report.Tasks, connSuffix)
	truncNote := ""
	if report.Truncated {
		truncNote = ", показано не всё"
	}
	_, _ = fmt.Fprintf(out, "Artel — %s (закрытые: %s, задач: %d%s)\n", tui.SanitizeInline(scopeLabel), closedLbl, len(rows), truncNote)
	if len(rows) == 0 {
		_, _ = fmt.Fprintln(out, "  Задач нет.")
		return 0
	}
	for _, r := range rows {
		num := r.requestID
		if r.shortID > 0 {
			num = fmt.Sprintf("#%d", r.shortID)
		}
		stage := strings.Join(r.stages, "/")
		if r.taskProgress != nil && r.taskProgress.Total > 0 {
			stage = fmt.Sprintf("%s (%d/%d)", stage, r.taskProgress.Completed, r.taskProgress.Total)
		} else if r.cardCount > 1 {
			stage = fmt.Sprintf("%s (%dк)", stage, r.cardCount)
		}
		goal := tui.Truncate(r.goal, 72)
		proj := tui.Truncate(r.projectName, 16)
		_, _ = fmt.Fprintf(out, "  %-6s [%-16s] %-16s %s\n", num, stage, proj, goal)
		for _, hint := range formatStatusRequestStopHints(r, connSuffix) {
			_, _ = fmt.Fprintf(out, "    ↳ %s\n", hint)
		}
		for _, c := range r.cards {
			cTitle := tui.Truncate(c.title, 72)
			_, _ = fmt.Fprintf(out, "    %-6s [%-16s] %s\n", fmt.Sprintf("#%d", c.shortID), c.stage, cTitle)
			if c.stopMsg != "" {
				_, _ = fmt.Fprintf(out, "      ↳ %s\n", c.stopMsg)
			}
		}
	}
	return 0
}

func isActiveTechOp(op *domain.KanbanTechOpSummary) bool {
	return op != nil && (op.Status == domain.TechOpStatusQueued || op.Status == domain.TechOpStatusRunning)
}

func isActiveCandidateReviewTechOp(op *domain.KanbanTechOpSummary) bool {
	return isActiveTechOp(op) && op.Kind == domain.TechOpKindCandidateReview
}

func isTaskChecking(t store.KanbanTaskItem) bool {
	return !domain.IsRequestClosed(t.RequestState) &&
		(t.ActiveReview != nil || isActiveTechOp(t.ActiveTechOp) || t.ActiveAcceptanceChecks || t.StageDetail == "card_check" || t.StageDetail == "final_check")
}

func statusStageLabelRU(t store.KanbanTaskItem) string {
	switch {
	case t.ClosedExternal || t.BoardStage == "closed_external" || t.RequestState == domain.RequestClosedExternal:
		return "закрыто внешне"
	case isTaskChecking(t):
		return "проверяется"
	case isTaskResultAwaitingMRPublish(t):
		return "ждёт MR"
	}
	switch t.BoardStage {
	case "waiting":
		return "ожидание"
	case "development":
		return "разработка"
	case "review":
		return "ревью"
	case "testing":
		return "проверка"
	case "delivery":
		return "поставка"
	case "done":
		return "готово"
	case "rejected":
		return "отклонён"
	default:
		return t.RequestState
	}
}
