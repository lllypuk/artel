package tui

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// WriteActionKind classifies the owner mutation being confirmed in ViewConfirmWrite.
type WriteActionKind string

const (
	WriteKindAnswerDecision WriteActionKind = "answer_decision"
	WriteKindPlanDecision   WriteActionKind = "plan_decision"
	WriteKindResearchRetry  WriteActionKind = "research_retry"
	WriteKindFollowUp       WriteActionKind = "follow_up"
	WriteKindSwitchExecutor WriteActionKind = "switch_executor"
)

// WriteModalStage tracks the explicit multi-step confirmation and reconciliation lifecycle.
type WriteModalStage string

const (
	WriteStageLoading      WriteModalStage = "loading"
	WriteStageSelect       WriteModalStage = "select"
	WriteStageConfirm      WriteModalStage = "confirm"
	WriteStageSubmitting   WriteModalStage = "submitting"
	WriteStageDone         WriteModalStage = "done"
	WriteStageConflict     WriteModalStage = "conflict"
	WriteStageUncertain    WriteModalStage = "uncertain"
	WriteStageRetryConfirm WriteModalStage = "retry_confirm"
	WriteStageError        WriteModalStage = "error"
)

// WriteModalState holds the isolated target and confirmation state for one
// owner write operation. Background snapshot/kanban refreshes NEVER mutate it.
// RequestID and DecisionID are fixed when the modal opens; plan fences
// (ExpectedVersion, ExpectedBlockID) are seeded on open, refreshed by explicit
// target loads, and frozen into the submission payload at Confirm.
type WriteModalState struct {
	OpSeq   uint64
	LoadGen uint64
	Stage   WriteModalStage
	Kind    WriteActionKind

	// Target identifiers fixed at open; plan fences populated by target loads
	// and copied into Frozen* fields when the owner confirms submission.
	RequestID       string
	ProjectName     string
	RequestGoal     string
	DecisionID      string
	ExpectedVersion int64
	ExpectedStatus  string
	ExpectedBlockID string

	// Target fields for Kanban follow-up (w) and switch-executor (s) actions.
	TargetCardID       string
	TargetRole         string
	TargetBlockEventID string
	SwitchBlockChanged bool
	SwitchProfiles     []acp.SafeRoleProfileSummary

	// Loaded target detail for user inspection.
	Decision                *domain.RequestDecision
	PlanApproval            *domain.RequestPlanApproval
	Proposal                *domain.RequestProposal
	RequestClosed           bool
	PlanGateActive          bool
	ConflictReloadPending   bool
	ConflictReloadSucceeded bool
	HistoryClipped          bool

	// Draft input controlled strictly by user keystrokes.
	SelectedOptionIdx int
	PlanAction        string // "approve" | "revise" | "reject" | "retry"
	Note              string
	EditingNote       bool

	// Immutable submission payload locked at Confirm (reused verbatim on retry
	// after receipt verification; NEVER regenerated while uncertain).
	IdempotencyKey      string
	FrozenMethod        string
	FrozenPath          string
	FrozenChoice        string
	FrozenPlanDecision  string
	FrozenNote          string
	FrozenVersion       int64
	FrozenStatus        string
	FrozenBlockID       string
	FrozenProfile       string
	FrozenProfileDigest string
	FrozenCardID        string
	FrozenRole          string
	FrozenBlockEventID  string

	StatusMessage   string
	ErrorMessage    string
	ReceiptChecking bool
}

// WriteLoadResult carries the fresh target details loaded for ViewConfirmWrite.
type WriteLoadResult struct {
	OpSeq              uint64
	LoadGen            uint64
	Decision           *domain.RequestDecision
	PlanApproval       *domain.RequestPlanApproval
	Proposal           *domain.RequestProposal
	RequestState       string
	RequestGoal        string
	RequestResult      *domain.RequestResult
	Profiles           []acp.SafeRoleProfileSummary
	ActiveBlockEventID string
	HistoryClipped     bool
	Err                error
}

// WriteSubmitResult carries the outcome of one POST owner mutation.
type WriteSubmitResult struct {
	OpSeq uint64
	Err   error
}

// WriteReceiptResult carries the outcome of GET /acp/v1/receipts/{key}.
type WriteReceiptResult struct {
	OpSeq   uint64
	Receipt store.MutationReceiptStatus
	Err     error
}

func (s *State) canWriteInboxItem(item InboxItem) bool {
	if !s.WriteEnabled || item.RequestID == "" {
		return false
	}
	if row, ok := s.findRequestRow(item.RequestID); ok && domain.IsRequestClosed(row.State) {
		return false
	}
	switch item.Kind {
	case InboxQuestion:
		if item.DecisionID == "" {
			return false
		}
		if pa := s.resolveRequestPlanApproval(item.RequestID, nil); pa != nil && pa.Required && pa.Status != domain.PlanApprovalApproved {
			return false
		}
		return true
	case InboxPlanApproval, InboxPlanBlocked:
		return true
	default:
		return false
	}
}

func (s *State) openWriteModalForInboxItem(item InboxItem) Action {
	if !s.canWriteInboxItem(item) {
		return Action{Kind: ActionNone}
	}
	switch item.Kind {
	case InboxQuestion:
		return s.openWriteModalForDecision(item.RequestID, item.ProjectName, item.RequestGoal, item.DecisionID)
	case InboxPlanApproval:
		return s.openWriteModalForPlan(item.RequestID, item.ProjectName, item.RequestGoal, WriteKindPlanDecision, item.PlanApproval)
	case InboxPlanBlocked:
		return s.openWriteModalForPlan(item.RequestID, item.ProjectName, item.RequestGoal, WriteKindResearchRetry, item.PlanApproval)
	default:
		return Action{Kind: ActionNone}
	}
}

func (s *State) openWriteModalForDecision(requestID, projectName, requestGoal, decisionID string) Action {
	if !s.WriteEnabled || requestID == "" || decisionID == "" {
		return Action{Kind: ActionNone}
	}
	s.writeOpSeq++
	m := &WriteModalState{
		OpSeq:       s.writeOpSeq,
		LoadGen:     1,
		Stage:       WriteStageLoading,
		Kind:        WriteKindAnswerDecision,
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: requestGoal,
		DecisionID:  decisionID,
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewConfirmWrite, WriteModal: m})
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
}

func (s *State) openWriteModalForPlan(requestID, projectName, requestGoal string, kind WriteActionKind, pa *domain.RequestPlanApproval) Action {
	if !s.WriteEnabled || requestID == "" {
		return Action{Kind: ActionNone}
	}
	s.writeOpSeq++
	m := &WriteModalState{
		OpSeq:       s.writeOpSeq,
		LoadGen:     1,
		Stage:       WriteStageLoading,
		Kind:        kind,
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: requestGoal,
	}
	if pa != nil {
		paCopy := *pa
		m.PlanApproval = &paCopy
		m.ExpectedVersion = paCopy.CurrentProposalVersion
		m.ExpectedStatus = paCopy.Status
		m.ExpectedBlockID = paCopy.BlockID
	}
	if kind == WriteKindResearchRetry {
		m.PlanAction = "retry"
	} else {
		m.PlanAction = domain.PlanDecisionApprove
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewConfirmWrite, WriteModal: m})
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
}

func (s *State) resolveRequestPlanApproval(requestID string, pa *domain.RequestPlanApproval) *domain.RequestPlanApproval {
	// Prefer the fresher Overview snapshot row when present so idle Request
	// views reflect plan-approval transitions immediately after Overview ticks.
	if s.HasSnapshot {
		if row, ok := s.findRequestRow(requestID); ok {
			if row.PlanApproval != nil {
				return row.PlanApproval
			}
			if !domain.IsRequestClosed(row.State) {
				return nil
			}
		}
	}
	return pa
}

func (s *State) canWriteAttention(d *AttentionDetail) bool {
	if !s.WriteEnabled || d == nil || d.Item.Kind != AttentionQuestion ||
		d.Resolved || d.requestClosedExternal || d.Item.DecisionID == "" || d.Item.RequestID == "" {
		return false
	}
	if row, ok := s.findRequestRow(d.Item.RequestID); ok {
		if domain.IsRequestClosed(row.State) {
			return false
		}
		if row.PlanApproval != nil && row.PlanApproval.Required && row.PlanApproval.Status != domain.PlanApprovalApproved {
			return false
		}
	}
	return true
}

func (s *State) canWriteRequest(d *RequestDetail) bool {
	if !s.WriteEnabled || d == nil || d.RequestID == "" {
		return false
	}
	if domain.IsRequestClosed(d.KnownState) {
		return false
	}
	if d.Request != nil && domain.IsRequestClosed(d.Request.State) {
		return false
	}
	if s.HasSnapshot {
		if row, ok := s.findRequestRow(d.RequestID); ok && domain.IsRequestClosed(row.State) {
			return false
		}
	}
	var pa *domain.RequestPlanApproval
	if d.Request != nil {
		pa = d.Request.PlanApproval
	}
	pa = s.resolveRequestPlanApproval(d.RequestID, pa)
	if pa != nil && pa.Required && pa.Status != domain.PlanApprovalApproved {
		return pa.Status == domain.PlanApprovalAwaitingApproval || pa.Status == domain.PlanApprovalResearchBlocked
	}
	for _, a := range s.Snapshot.Attention {
		if a.Kind == AttentionQuestion && a.RequestID == d.RequestID && a.DecisionID != "" {
			return true
		}
	}
	return false
}

func (s *State) openWriteModalForRequest(requestID, projectName, requestGoal string, pa *domain.RequestPlanApproval) Action {
	if !s.WriteEnabled || requestID == "" {
		return Action{Kind: ActionNone}
	}
	// Resolve the plan approval gate BEFORE selecting an open question: when
	// plan approval is pending/awaiting/blocked, the server forbids answering
	// questions until the plan gate is cleared.
	pa = s.resolveRequestPlanApproval(requestID, pa)
	if pa != nil && pa.Required && pa.Status != domain.PlanApprovalApproved {
		switch pa.Status {
		case domain.PlanApprovalAwaitingApproval:
			return s.openWriteModalForPlan(requestID, projectName, requestGoal, WriteKindPlanDecision, pa)
		case domain.PlanApprovalResearchBlocked:
			return s.openWriteModalForPlan(requestID, projectName, requestGoal, WriteKindResearchRetry, pa)
		default:
			return Action{Kind: ActionNone}
		}
	}
	for _, a := range s.Snapshot.Attention {
		if a.Kind == AttentionQuestion && a.RequestID == requestID && a.DecisionID != "" {
			return s.openWriteModalForDecision(requestID, projectName, requestGoal, a.DecisionID)
		}
	}
	return Action{Kind: ActionNone}
}

func (m *WriteModalState) selectRecommendedOption() {
	if m.Decision == nil || len(m.Decision.Options) == 0 {
		m.SelectedOptionIdx = 0
		return
	}
	for i, opt := range m.Decision.Options {
		if opt == m.Decision.Recommendation {
			m.SelectedOptionIdx = i
			return
		}
	}
	m.SelectedOptionIdx = 0
}

func (s *State) resetWriteModalScroll(opSeq uint64) {
	for i := len(s.Views) - 1; i >= 0; i-- {
		if s.Views[i].Kind == ViewConfirmWrite && s.Views[i].WriteModal != nil && s.Views[i].WriteModal.OpSeq == opSeq {
			s.Views[i].Scroll = 0
			s.Views[i].scrollToEnd = false
			return
		}
	}
}

// ApplyWriteLoadResult updates the top WriteModalState only if OpSeq, LoadGen,
// and Stage still match an active load or conflict reload. Preserves user's
// Note draft across conflict reloads without auto-applying.
func (s *State) ApplyWriteLoadResult(res WriteLoadResult) {
	m := s.findWriteModal(res.OpSeq)
	if m == nil {
		return
	}
	if m.Stage != WriteStageLoading && m.Stage != WriteStageConflict {
		return
	}
	if res.LoadGen != 0 && res.LoadGen != m.LoadGen {
		return
	}
	prevStage := m.Stage
	if res.RequestGoal != "" && m.RequestGoal == "" {
		m.RequestGoal = res.RequestGoal
	}
	if res.Err != nil {
		errRU := formatLoadErrorRU(res.Err)
		if m.Stage == WriteStageConflict {
			m.ConflictReloadPending = false
			m.ConflictReloadSucceeded = false
			m.StatusMessage = "Не удалось перечитать актуальное состояние (" + errRU + "). Нажмите r/Enter чтобы повторить загрузку."
			return
		}
		m.Stage = WriteStageError
		m.ErrorMessage = "Не удалось загрузить данные цели: " + errRU
		s.resetWriteModalScroll(m.OpSeq)
		return
	}
	if m.Kind == WriteKindFollowUp || m.Kind == WriteKindSwitchExecutor {
		s.applyKanbanActionWriteLoad(m, res, prevStage)
		return
	}
	m.RequestClosed = domain.IsRequestClosed(res.RequestState)
	m.PlanGateActive = false
	if m.RequestClosed {
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		m.Stage = WriteStageConflict
		if m.ErrorMessage == "" {
			m.ErrorMessage = "Запрос уже закрыт (" + requestStateRU(res.RequestState) + ")."
		}
		m.StatusMessage = "Запрос перешёл в состояние «" + requestStateRU(res.RequestState) + "» — действие больше не применимо."
		if m.Stage != prevStage {
			s.resetWriteModalScroll(m.OpSeq)
		}
		return
	}
	if m.Kind == WriteKindAnswerDecision {
		m.applyLoadedDecision(res.Decision, res.PlanApproval, res.HistoryClipped)
	} else {
		m.applyLoadedPlan(res.PlanApproval, res.Proposal)
	}
	if m.Stage != prevStage {
		s.resetWriteModalScroll(m.OpSeq)
	}
}

func (m *WriteModalState) applyLoadedDecision(dec *domain.RequestDecision, pa *domain.RequestPlanApproval, clipped bool) {
	if pa != nil && pa.Required && pa.Status != domain.PlanApprovalApproved {
		m.PlanGateActive = true
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		m.Stage = WriteStageConflict
		if m.ErrorMessage == "" {
			m.ErrorMessage = "Ответ на вопрос заблокирован до согласования плана."
		}
		m.StatusMessage = "Согласование плана активно (" + planApprovalStatusRU(pa.Status) + ") — сначала завершите согласование плана."
		return
	}
	if dec == nil {
		if clipped {
			m.HistoryClipped = true
			if m.Stage == WriteStageConflict {
				m.ConflictReloadPending = false
				m.ConflictReloadSucceeded = false
				m.StatusMessage = "Вопрос находится за пределами загруженного окна истории — нажмите r/Enter для продолжения сканирования."
				return
			}
			m.Stage = WriteStageLoading
			m.StatusMessage = "Вопрос находится за пределами первого окна истории — нажмите r/Enter для продолжения поиска или Esc."
			return
		}
		m.HistoryClipped = false
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = false
		m.Stage = WriteStageError
		m.ErrorMessage = "Вопрос не найден в журнале запроса."
		return
	}
	m.HistoryClipped = false
	dCopy := *dec
	m.Decision = &dCopy
	if dCopy.Choice != "" {
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		m.Stage = WriteStageConflict
		if m.ErrorMessage == "" {
			m.ErrorMessage = "На этот вопрос уже записан ответ."
		}
		m.StatusMessage = "Актуальное состояние загружено: выбран «" + SanitizeInline(dCopy.Choice) + "»."
		return
	}
	if m.Stage == WriteStageConflict {
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		m.StatusMessage = "Вопрос перечитан. Нажмите r/Enter чтобы выбрать вариант заново — автоприменение отключено."
		return
	}
	m.selectRecommendedOption()
	m.Stage = WriteStageSelect
}

func (m *WriteModalState) applyLoadedPlan(pa *domain.RequestPlanApproval, prop *domain.RequestProposal) {
	if pa == nil || !pa.Required {
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = false
		m.Stage = WriteStageError
		m.ErrorMessage = "Для этого запроса согласование плана не активно."
		return
	}
	paCopy := *pa
	m.PlanApproval = &paCopy
	if prop != nil {
		pCopy := *prop
		m.Proposal = &pCopy
	} else {
		m.Proposal = nil
	}
	m.ExpectedVersion = paCopy.CurrentProposalVersion
	m.ExpectedStatus = paCopy.Status
	m.ExpectedBlockID = paCopy.BlockID
	if m.Stage == WriteStageConflict {
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		m.StatusMessage = fmt.Sprintf("Актуальное состояние перечитано: %s (v%d). Черновик комментария сохранён, автоприменение отключено.", planApprovalStatusRU(paCopy.Status), paCopy.CurrentProposalVersion)
		return
	}
	switch paCopy.Status {
	case domain.PlanApprovalAwaitingApproval:
		m.Kind = WriteKindPlanDecision
		if m.PlanAction == "" || m.PlanAction == "retry" {
			m.PlanAction = domain.PlanDecisionApprove
		}
		m.Stage = WriteStageSelect
	case domain.PlanApprovalResearchBlocked:
		m.Kind = WriteKindResearchRetry
		if m.PlanAction != "retry" && m.PlanAction != domain.PlanDecisionReject {
			m.PlanAction = "retry"
		}
		m.Stage = WriteStageSelect
	default:
		m.ConflictReloadSucceeded = true
		m.Stage = WriteStageConflict
		m.ErrorMessage = fmt.Sprintf("Состояние плана изменилось (%s) — действие больше не применимо.", planApprovalStatusRU(paCopy.Status))
	}
}

// ApplyWriteSubmitResult updates ViewConfirmWrite after one POST attempt.
func (s *State) ApplyWriteSubmitResult(res WriteSubmitResult) Action {
	m := s.findWriteModal(res.OpSeq)
	if m == nil {
		return Action{Kind: ActionNone}
	}
	s.resetWriteModalScroll(m.OpSeq)
	if res.Err == nil {
		m.Stage = WriteStageDone
		m.ErrorMessage = ""
		m.StatusMessage = "Ответ записан и подтверждён сервером."
		return Action{Kind: ActionRefresh}
	}
	if errors.Is(res.Err, ErrUnauthorized) {
		m.Stage = WriteStageError
		m.ErrorMessage = "Ошибка авторизации (HTTP 401): проверьте токен владельца."
		return Action{Kind: ActionNone}
	}
	var wErr *WriteHTTPStatusError
	if errors.As(res.Err, &wErr) {
		if wErr.IsConflict() {
			return s.enterWriteConflictReload(m, "Конфликт версий (HTTP 409): "+wErr.Message)
		}
		if wErr.IsUncertain() {
			// KEEP exact IdempotencyKey and frozen payload!
			m.Stage = WriteStageUncertain
			m.ReceiptChecking = false
			m.ErrorMessage = wErr.Message
			m.StatusMessage = "Уточняем результат: сверьте состояние по квитанции до повтора (новый ключ не создаётся)."
			return Action{Kind: ActionNone}
		}
		m.Stage = WriteStageError
		m.ErrorMessage = wErr.Message
		return Action{Kind: ActionNone}
	}
	m.Stage = WriteStageUncertain
	m.ReceiptChecking = false
	m.ErrorMessage = res.Err.Error()
	m.StatusMessage = "Уточняем результат: сверьте состояние по квитанции до повтора."
	return Action{Kind: ActionNone}
}

func (s *State) enterWriteConflictReload(m *WriteModalState, errMsg string) Action {
	m.Stage = WriteStageConflict
	m.ConflictReloadPending = true
	m.ConflictReloadSucceeded = false
	m.LoadGen++
	m.ErrorMessage = errMsg
	m.StatusMessage = "Перечитываем актуальное состояние… Черновик комментария сохранён."
	m.IdempotencyKey = ""
	s.resetWriteModalScroll(m.OpSeq)
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
}

// ApplyWriteReceiptResult handles the read-only GET /acp/v1/receipts/{key} response.
func (s *State) ApplyWriteReceiptResult(res WriteReceiptResult) Action {
	m := s.findWriteModal(res.OpSeq)
	if m == nil {
		return Action{Kind: ActionNone}
	}
	m.ReceiptChecking = false
	if m.Stage != WriteStageUncertain {
		return Action{Kind: ActionNone}
	}
	if res.Err != nil {
		m.Stage = WriteStageUncertain
		m.StatusMessage = "Сверка квитанции не удалась (" + formatLoadErrorRU(res.Err) + "). Повторите сверку (r/Enter) или закройте (Esc)."
		return Action{Kind: ActionNone}
	}
	if !res.Receipt.Found {
		m.Stage = WriteStageRetryConfirm
		m.ErrorMessage = ""
		m.StatusMessage = "Квитанция не найдена — операция ещё не записана на сервере. Повторить отправку с тем же ключом?"
		s.resetWriteModalScroll(m.OpSeq)
		return Action{Kind: ActionNone}
	}
	if res.Receipt.Method != m.FrozenMethod || res.Receipt.Path != m.FrozenPath {
		m.Stage = WriteStageError
		m.ErrorMessage = "Квитанция с этим ключом относится к другой операции — повтор запрещён."
		s.resetWriteModalScroll(m.OpSeq)
		return Action{Kind: ActionNone}
	}
	if res.Receipt.Status == 0 {
		m.Stage = WriteStageUncertain
		m.StatusMessage = "Уточняем результат: операция ещё выполняется на сервере. Повторите сверку (r/Enter)."
		return Action{Kind: ActionNone}
	}
	if res.Receipt.Status >= 200 && res.Receipt.Status < 300 {
		m.Stage = WriteStageDone
		m.ErrorMessage = ""
		m.StatusMessage = "Подтверждено по квитанции: ответ уже записан на сервере (повтор не требуется)."
		s.resetWriteModalScroll(m.OpSeq)
		return Action{Kind: ActionRefresh}
	}
	return s.enterWriteConflictReload(m, fmt.Sprintf("Квитанция зафиксировала отказ сервера (HTTP %d).", res.Receipt.Status))
}

func (s *State) findWriteModal(opSeq uint64) *WriteModalState {
	for i := len(s.Views) - 1; i >= 0; i-- {
		if s.Views[i].Kind == ViewConfirmWrite && s.Views[i].WriteModal != nil && s.Views[i].WriteModal.OpSeq == opSeq {
			return s.Views[i].WriteModal
		}
	}
	return nil
}

func (s *State) handleWriteModalKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	m := cur.WriteModal
	if m == nil {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if m.Stage == WriteStageSubmitting {
		return Action{Kind: ActionNone}
	}
	if m.Stage == WriteStageSelect && m.EditingNote {
		return m.handleNoteEditKey(k)
	}
	if k.Code == KeyPaste {
		// Bracketed paste is strictly ignored outside the note editor so pasted
		// newlines or characters can never advance confirmation or submit.
		return Action{Kind: ActionNone}
	}
	switch m.Stage {
	case WriteStageLoading:
		if isBackKey(k) {
			s.popView()
			return s.refreshActionForCurrentView()
		}
		if m.HistoryClipped && (matchRune(k, "rRкК") || k.Code == KeyEnter) {
			m.LoadGen++
			m.HistoryClipped = false
			m.StatusMessage = "Продолжаем поиск вопроса в истории…"
			return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
		}
		return Action{Kind: ActionNone}
	case WriteStageSelect:
		return s.handleWriteSelectKey(cur, m, k, pageHeight)
	case WriteStageConfirm:
		return s.handleWriteConfirmKey(cur, m, k, pageHeight)
	default:
		return s.handleWriteOutcomeStageKey(cur, m, k, pageHeight)
	}
}

func (s *State) handleWriteOutcomeStageKey(cur *ViewFrame, m *WriteModalState, k Key, pageHeight int) Action {
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if applyDetailScrollKey(cur, k, pageHeight) {
		return Action{Kind: ActionNone}
	}
	switch m.Stage {
	case WriteStageDone, WriteStageError:
		if k.Code == KeyEnter {
			s.popView()
			return s.refreshActionForCurrentView()
		}
	case WriteStageConflict:
		if matchRune(k, "rRкК") || k.Code == KeyEnter {
			return s.resumeAfterWriteConflict(m)
		}
	case WriteStageUncertain:
		if (matchRune(k, "rRкК") || k.Code == KeyEnter) && !m.ReceiptChecking {
			m.ReceiptChecking = true
			m.StatusMessage = "Уточняем результат: проверяем квитанцию на сервере…"
			return Action{Kind: ActionCheckWriteReceipt, WriteOpSeq: m.OpSeq}
		}
	case WriteStageRetryConfirm:
		if matchRune(k, "yYнН") || k.Code == KeyEnter {
			m.Stage = WriteStageSubmitting
			m.StatusMessage = "Повторная отправка с тем же ключом идемпотентности…"
			s.resetWriteModalScroll(m.OpSeq)
			return Action{Kind: ActionSubmitWrite, WriteOpSeq: m.OpSeq}
		}
	}
	return Action{Kind: ActionNone}
}

func (s *State) resumeAfterWriteConflict(m *WriteModalState) Action {
	if m.ConflictReloadPending {
		return Action{Kind: ActionNone}
	}
	if !m.ConflictReloadSucceeded || m.RequestClosed || m.PlanGateActive {
		m.ConflictReloadPending = true
		m.ConflictReloadSucceeded = false
		m.LoadGen++
		m.StatusMessage = "Перечитываем актуальное состояние… Черновик комментария сохранён."
		return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
	}
	if m.Kind == WriteKindAnswerDecision {
		if m.Decision != nil && m.Decision.Choice == "" {
			m.ErrorMessage = ""
			m.StatusMessage = ""
			m.Stage = WriteStageSelect
			s.resetWriteModalScroll(m.OpSeq)
			return Action{Kind: ActionNone}
		}
		m.ConflictReloadPending = true
		m.ConflictReloadSucceeded = false
		m.LoadGen++
		return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
	}
	if m.Kind == WriteKindFollowUp {
		m.ErrorMessage = ""
		m.StatusMessage = ""
		m.Stage = WriteStageSelect
		m.EditingNote = true
		s.resetWriteModalScroll(m.OpSeq)
		return Action{Kind: ActionNone}
	}
	if m.Kind == WriteKindSwitchExecutor {
		if m.SwitchBlockChanged {
			// Never silently adopt a changed block_event_id; owner must close and reopen.
			return Action{Kind: ActionNone}
		}
		if len(m.SwitchProfiles) > 0 {
			if m.SelectedOptionIdx >= len(m.SwitchProfiles) {
				m.SelectedOptionIdx = 0
			}
			m.ErrorMessage = ""
			m.StatusMessage = ""
			m.Stage = WriteStageSelect
			s.resetWriteModalScroll(m.OpSeq)
			return Action{Kind: ActionNone}
		}
		m.ConflictReloadPending = true
		m.ConflictReloadSucceeded = false
		m.LoadGen++
		return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
	}
	if m.PlanApproval != nil {
		switch m.PlanApproval.Status {
		case domain.PlanApprovalAwaitingApproval:
			m.Kind = WriteKindPlanDecision
			if m.PlanAction == "" || m.PlanAction == "retry" {
				m.PlanAction = domain.PlanDecisionApprove
			}
			m.ExpectedVersion = m.PlanApproval.CurrentProposalVersion
			m.ExpectedBlockID = ""
			m.ErrorMessage = ""
			m.StatusMessage = ""
			m.Stage = WriteStageSelect
			s.resetWriteModalScroll(m.OpSeq)
			return Action{Kind: ActionNone}
		case domain.PlanApprovalResearchBlocked:
			m.Kind = WriteKindResearchRetry
			if m.PlanAction != "retry" && m.PlanAction != domain.PlanDecisionReject {
				m.PlanAction = "retry"
			}
			m.ExpectedVersion = m.PlanApproval.CurrentProposalVersion
			m.ExpectedBlockID = m.PlanApproval.BlockID
			m.ErrorMessage = ""
			m.StatusMessage = ""
			m.Stage = WriteStageSelect
			s.resetWriteModalScroll(m.OpSeq)
			return Action{Kind: ActionNone}
		}
	}
	m.ConflictReloadPending = true
	m.ConflictReloadSucceeded = false
	m.LoadGen++
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
}

func (m *WriteModalState) handleNoteEditKey(k Key) Action {
	switch k.Code {
	case KeyEsc, KeyEnter:
		m.EditingNote = false
		return Action{Kind: ActionNone}
	case KeyBackspace:
		runes := []rune(m.Note)
		if len(runes) > 0 {
			m.Note = string(runes[:len(runes)-1])
		}
		return Action{Kind: ActionNone}
	case KeyRune:
		if unicode.IsPrint(k.Rune) && len(m.Note)+4 <= domain.RequestPlanDecisionMaxNoteBytes {
			m.Note += string(k.Rune)
		}
		return Action{Kind: ActionNone}
	case KeyPaste:
		m.appendPastedNoteText(k.Text)
		return Action{Kind: ActionNone}
	}
	return Action{Kind: ActionNone}
}

func (m *WriteModalState) appendPastedNoteText(raw string) {
	// Collapse pasted CR/LF into single spaces and append only printable runes
	// within RequestPlanDecisionMaxNoteBytes without ever triggering Enter/Confirm.
	var b strings.Builder
	prevSpace := false
	for _, r := range raw {
		if r == '\r' || r == '\n' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsPrint(r) {
			b.WriteRune(r)
			prevSpace = r == ' '
		}
	}
	for _, r := range b.String() {
		s := string(r)
		if len(m.Note)+len(s) > domain.RequestPlanDecisionMaxNoteBytes {
			break
		}
		m.Note += s
	}
}

func (s *State) handleWriteSelectKey(cur *ViewFrame, m *WriteModalState, k Key, pageHeight int) Action {
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	switch k.Code {
	case KeyPageUp:
		cur.scrollToEnd = false
		cur.Scroll = max(0, cur.Scroll-max(1, pageHeight/2))
		return Action{Kind: ActionNone}
	case KeyPageDown:
		if !cur.scrollToEnd {
			cur.Scroll += max(1, pageHeight/2)
		}
		return Action{Kind: ActionNone}
	case KeyHome:
		cur.scrollToEnd = false
		cur.Scroll = 0
		return Action{Kind: ActionNone}
	case KeyEnd:
		cur.scrollToEnd = true
		return Action{Kind: ActionNone}
	}
	switch m.Kind {
	case WriteKindAnswerDecision:
		return s.handleSelectDecisionKey(cur, m, k)
	case WriteKindFollowUp:
		return s.handleSelectFollowUpKey(cur, m, k)
	case WriteKindSwitchExecutor:
		return s.handleSelectSwitchExecutorKey(cur, m, k)
	default:
		return s.handleSelectPlanKey(cur, m, k)
	}
}

func (s *State) handleSelectDecisionKey(cur *ViewFrame, m *WriteModalState, k Key) Action {
	if m.Decision == nil || len(m.Decision.Options) == 0 {
		return Action{Kind: ActionNone}
	}
	n := len(m.Decision.Options)
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		m.SelectedOptionIdx = max(0, m.SelectedOptionIdx-1)
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		m.SelectedOptionIdx = min(n-1, m.SelectedOptionIdx+1)
	case k.Code == KeyRune && k.Rune >= '1' && k.Rune <= '9':
		idx := int(k.Rune - '1')
		if idx < n {
			m.SelectedOptionIdx = idx
		}
	case k.Code == KeyEnter:
		m.ErrorMessage = ""
		m.Stage = WriteStageConfirm
		cur.Scroll = 0
		cur.scrollToEnd = false
	}
	return Action{Kind: ActionNone}
}

func (s *State) handleSelectPlanKey(cur *ViewFrame, m *WriteModalState, k Key) Action {
	if matchRune(k, "eEуУ") {
		m.EditingNote = true
		m.ErrorMessage = ""
		cur.Scroll = 0
		cur.scrollToEnd = false
		return Action{Kind: ActionNone}
	}
	if m.Kind == WriteKindPlanDecision {
		switch {
		case matchRune(k, "1"):
			m.PlanAction = domain.PlanDecisionApprove
			m.ErrorMessage = ""
		case matchRune(k, "2"):
			m.PlanAction = domain.PlanDecisionRevise
			m.ErrorMessage = ""
		case matchRune(k, "3"):
			m.PlanAction = domain.PlanDecisionReject
			m.ErrorMessage = ""
		case k.Code == KeyUp || matchRune(k, "kKлЛ"):
			m.PlanAction = prevPlanAction(m.PlanAction)
			m.ErrorMessage = ""
		case k.Code == KeyDown || matchRune(k, "jJоО"):
			m.PlanAction = nextPlanAction(m.PlanAction)
			m.ErrorMessage = ""
		case k.Code == KeyEnter:
			if (m.PlanAction == domain.PlanDecisionRevise || m.PlanAction == domain.PlanDecisionReject) && strings.TrimSpace(m.Note) == "" {
				m.ErrorMessage = "Для доработки (revise) и отклонения (reject) требуется комментарий — нажмите e для ввода."
				cur.Scroll = 0
				cur.scrollToEnd = false
				return Action{Kind: ActionNone}
			}
			m.ErrorMessage = ""
			m.Stage = WriteStageConfirm
			cur.Scroll = 0
			cur.scrollToEnd = false
		}
		return Action{Kind: ActionNone}
	}
	// WriteKindResearchRetry: 1 = retry, 2 = reject
	switch {
	case matchRune(k, "1"), k.Code == KeyUp, matchRune(k, "kKлЛ"):
		m.PlanAction = "retry"
		m.ErrorMessage = ""
	case matchRune(k, "2"), k.Code == KeyDown, matchRune(k, "jJоО"):
		m.PlanAction = domain.PlanDecisionReject
		m.ErrorMessage = ""
	case k.Code == KeyEnter:
		if m.PlanAction == domain.PlanDecisionReject && strings.TrimSpace(m.Note) == "" {
			m.ErrorMessage = "Для отклонения (reject) требуется комментарий — нажмите e для ввода."
			cur.Scroll = 0
			cur.scrollToEnd = false
			return Action{Kind: ActionNone}
		}
		m.ErrorMessage = ""
		m.Stage = WriteStageConfirm
		cur.Scroll = 0
		cur.scrollToEnd = false
	}
	return Action{Kind: ActionNone}
}

func nextPlanAction(cur string) string {
	switch cur {
	case domain.PlanDecisionApprove:
		return domain.PlanDecisionRevise
	case domain.PlanDecisionRevise:
		return domain.PlanDecisionReject
	default:
		return domain.PlanDecisionReject
	}
}

func prevPlanAction(cur string) string {
	switch cur {
	case domain.PlanDecisionReject:
		return domain.PlanDecisionRevise
	case domain.PlanDecisionRevise:
		return domain.PlanDecisionApprove
	default:
		return domain.PlanDecisionApprove
	}
}

func (s *State) handleWriteConfirmKey(cur *ViewFrame, m *WriteModalState, k Key, pageHeight int) Action {
	if isBackKey(k) {
		m.Stage = WriteStageSelect
		cur.Scroll = 0
		cur.scrollToEnd = false
		return Action{Kind: ActionNone}
	}
	if applyDetailScrollKey(cur, k, pageHeight) {
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "yYнН") || k.Code == KeyEnter {
		m.lockSubmissionPayload()
		m.Stage = WriteStageSubmitting
		m.StatusMessage = "Отправка подтверждённого ответа в arteld…"
		cur.Scroll = 0
		cur.scrollToEnd = false
		return Action{Kind: ActionSubmitWrite, WriteOpSeq: m.OpSeq}
	}
	return Action{Kind: ActionNone}
}

// lockSubmissionPayload freezes the exact mutation payload and mints one
// IdempotencyKey before dispatch so background refreshes or uncertain retries
// can never target a neighbor or duplicate the write.
func (m *WriteModalState) lockSubmissionPayload() {
	if m.IdempotencyKey == "" {
		m.IdempotencyKey = uuid.NewV4().String()
	}
	switch {
	case m.Kind == WriteKindFollowUp:
		m.FrozenMethod = "ACP"
		m.FrozenPath = "follow-up"
		m.FrozenNote = strings.TrimSpace(m.Note)
	case m.Kind == WriteKindSwitchExecutor:
		m.FrozenMethod = "ACP"
		m.FrozenPath = "switch-executor"
		m.FrozenCardID = m.TargetCardID
		m.FrozenRole = m.TargetRole
		m.FrozenBlockEventID = m.TargetBlockEventID
		if m.SelectedOptionIdx >= 0 && m.SelectedOptionIdx < len(m.SwitchProfiles) {
			m.FrozenProfile = m.SwitchProfiles[m.SelectedOptionIdx].Name
			m.FrozenProfileDigest = m.SwitchProfiles[m.SelectedOptionIdx].Version
		}
	case m.Kind == WriteKindAnswerDecision:
		m.FrozenMethod = "ACP"
		m.FrozenPath = "answer"
		if m.Decision != nil && m.SelectedOptionIdx >= 0 && m.SelectedOptionIdx < len(m.Decision.Options) {
			m.FrozenChoice = m.Decision.Options[m.SelectedOptionIdx]
		}
	case m.Kind == WriteKindResearchRetry && m.PlanAction == "retry":
		m.FrozenMethod = "POST"
		m.FrozenPath = "/acp/v1/requests/" + m.RequestID + "/research-retry"
		m.FrozenVersion = m.ExpectedVersion
		m.FrozenBlockID = m.ExpectedBlockID
		m.FrozenNote = strings.TrimSpace(m.Note)
	default:
		m.FrozenMethod = "POST"
		m.FrozenPath = "/acp/v1/requests/" + m.RequestID + "/plan-decision"
		m.FrozenPlanDecision = m.PlanAction
		m.FrozenVersion = m.ExpectedVersion
		m.FrozenNote = strings.TrimSpace(m.Note)
		if m.Kind == WriteKindResearchRetry && m.PlanAction == domain.PlanDecisionReject {
			m.FrozenStatus = domain.PlanApprovalResearchBlocked
			m.FrozenBlockID = m.ExpectedBlockID
		} else {
			m.FrozenStatus = domain.PlanApprovalAwaitingApproval
			m.FrozenBlockID = ""
		}
	}
}

func renderWriteModalBody(s *State, cur *ViewFrame, width, bodyHeight int) []styledLine {
	m := cur.WriteModal
	if m == nil {
		return []styledLine{{text: "  Окно записи недоступно.", style: ansiDim}}
	}
	sec := s.Secret
	lines := []styledLine{
		{text: " ЗАПИСЬ ВЛАДЕЛЬЦА (--write) · " + writeModalTitleRU(m), style: ansiBoldYel},
		{text: fmt.Sprintf(" Проект: %s · Запрос: %s · %s",
			SanitizeInline(RedactSecret(m.ProjectName, sec)),
			ShortID(m.RequestID),
			SanitizeInline(RedactSecret(m.RequestGoal, sec)),
		), style: ansiCyan},
	}
	switch m.Stage {
	case WriteStageLoading:
		msg := "  Загрузка актуальных данных цели…"
		if m.StatusMessage != "" {
			msg = "  " + m.StatusMessage
		}
		lines = append(lines, styledLine{}, styledLine{text: msg, style: ansiYellow})
	case WriteStageSelect:
		lines = appendWriteSelectLines(lines, m, width, sec)
	case WriteStageConfirm:
		lines = appendWriteConfirmLines(lines, m, width, sec)
	case WriteStageSubmitting:
		lines = append(lines, styledLine{}, styledLine{text: "  " + m.StatusMessage, style: ansiYellow})
	case WriteStageDone:
		lines = append(lines, styledLine{}, styledLine{text: "  ✓ " + m.StatusMessage, style: ansiBoldGrn},
			styledLine{text: "  Нажмите Enter или Esc чтобы вернуться.", style: ansiDim})
	case WriteStageConflict:
		lines = appendWriteConflictLines(lines, m, width, sec)
	case WriteStageUncertain:
		lines = appendWriteUncertainLines(lines, m, width)
	case WriteStageRetryConfirm:
		lines = appendWriteRetryConfirmLines(lines, m, width)
	case WriteStageError:
		lines = append(lines, styledLine{}, styledLine{text: "  Ошибка: " + SanitizeInline(m.ErrorMessage), style: ansiBoldRed},
			styledLine{text: "  Нажмите Esc чтобы вернуться.", style: ansiDim})
	}
	if m.Stage == WriteStageSelect && m.EditingNote {
		keepNoteCursorVisible(lines, cur, bodyHeight)
	}
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func keepNoteCursorVisible(lines []styledLine, cur *ViewFrame, bodyHeight int) {
	if bodyHeight <= 0 {
		return
	}
	cursorLine := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.ContainsRune(lines[i].text, '▌') {
			cursorLine = i
			break
		}
	}
	if cursorLine < 0 {
		return
	}
	cur.scrollToEnd = false
	if cursorLine < cur.Scroll {
		cur.Scroll = cursorLine
	}
	if cursorLine >= cur.Scroll+bodyHeight {
		cur.Scroll = cursorLine - bodyHeight + 1
	}
}

func writeModalTitleRU(m *WriteModalState) string {
	switch m.Kind {
	case WriteKindAnswerDecision:
		return "Ответ на вопрос " + ShortID(m.DecisionID)
	case WriteKindResearchRetry:
		return fmt.Sprintf("Заблокированное исследование плана (v%d)", m.ExpectedVersion)
	case WriteKindFollowUp:
		return "Создание follow-up от завершённой задачи"
	case WriteKindSwitchExecutor:
		return "Переключение исполнителя (switch-executor)"
	default:
		return fmt.Sprintf("Согласование плана (v%d)", m.ExpectedVersion)
	}
}

func appendWriteSelectLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	if m.Kind == WriteKindFollowUp || m.Kind == WriteKindSwitchExecutor {
		return appendKanbanActionSelectLines(lines, m, width, sec)
	}
	if m.Kind == WriteKindAnswerDecision && m.Decision != nil {
		if m.Decision.Scope != "" {
			lines = appendWrappedSection(lines, "Область решения:", m.Decision.Scope, width, "", sec)
		}
		lines = appendWrappedSection(lines, "Вопрос:", m.Decision.Question, width, ansiBold, sec)
		lines = append(lines, styledLine{}, styledLine{text: " Выберите вариант (↑/↓ или 1..9, PgUp/PgDn прокрутка, Enter — подтверждение):", style: ansiBoldCyn})
		for i, opt := range m.Decision.Options {
			prefix := fmt.Sprintf("  %d. ", i+1)
			style := ""
			if i == m.SelectedOptionIdx {
				prefix = fmt.Sprintf("> %d. ", i+1)
				style = ansiReverse
			}
			label := FormatExactRepr(opt, sec)
			if opt == m.Decision.Recommendation {
				label += " [рекомендовано]"
			}
			indent := strings.Repeat(" ", DisplayWidth(prefix))
			wrapped := WrapPreservingSpaces(label, max(10, width-DisplayWidth(prefix)))
			for j, wl := range wrapped {
				if j == 0 {
					lines = append(lines, styledLine{text: prefix + wl, style: style})
				} else {
					lines = append(lines, styledLine{text: indent + wl, style: style})
				}
			}
		}
		return lines
	}
	// Place action controls, note editor, and validation error BEFORE the full
	// proposal text so they stay immediately visible even on long proposals.
	lines = appendPlanControlsLines(lines, m, width, sec)
	if m.Proposal != nil && m.Proposal.ProposalText != "" {
		lines = appendWrappedSection(lines, fmt.Sprintf("Предложение плана v%d (база %s):", m.Proposal.Version, ShortID(m.Proposal.BaseRevision)), m.Proposal.ProposalText, width, "", sec)
	}
	return lines
}

type planModalOption struct {
	key, act, label string
}

func planModalOptions(kind WriteActionKind) ([]planModalOption, string) {
	if kind == WriteKindPlanDecision {
		return []planModalOption{
			{"1", domain.PlanDecisionApprove, "Одобрить план (approve) — разблокировать запуск координатора"},
			{"2", domain.PlanDecisionRevise, "Отправить на доработку (revise) — требуется комментарий"},
			{"3", domain.PlanDecisionReject, "Отклонить запрос (reject) — терминально закрыть Request (требуется комментарий)"},
		}, "1..3"
	}
	return []planModalOption{
		{"1", "retry", "Повторить исследование плана (research-retry)"},
		{"2", domain.PlanDecisionReject, "Отклонить запрос (reject) — терминально закрыть Request (требуется комментарий)"},
	}, "1..2"
}

func appendPlanControlsLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	if m.PlanApproval != nil && m.PlanApproval.BlockReasonCode != "" {
		lines = append(lines, styledLine{}, styledLine{
			text:  " Причина блокировки: " + SanitizeInline(m.PlanApproval.BlockReasonCode) + " · блок " + ShortID(m.ExpectedBlockID),
			style: ansiRed,
		})
	}
	opts, keyRange := planModalOptions(m.Kind)
	lines = append(lines, styledLine{}, styledLine{
		text:  fmt.Sprintf(" Выберите действие (↑/↓ или %s, e — комментарий, PgUp/Dn — прокрутка, Enter — подтверждение):", keyRange),
		style: ansiBoldCyn,
	})
	for _, o := range opts {
		p := "  " + o.key + ". "
		st := ""
		if m.PlanAction == o.act {
			p = "> " + o.key + ". "
			st = ansiReverse
		}
		for j, wl := range WrapText(o.label, max(10, width-DisplayWidth(p))) {
			if j == 0 {
				lines = append(lines, styledLine{text: p + wl, style: st})
			} else {
				lines = append(lines, styledLine{text: "     " + wl, style: st})
			}
		}
	}
	noteLabel := " Комментарий (нажмите e для ввода):"
	if m.EditingNote {
		noteLabel = " Ввод комментария (Enter/Esc завершить ввод):"
	}
	lines = append(lines, styledLine{}, styledLine{text: noteLabel, style: ansiBoldCyn})
	noteVal := SanitizePreservingSpaces(RedactSecret(m.Note, sec))
	if m.EditingNote {
		noteVal += "▌"
	} else if noteVal == "" {
		noteVal = "(пусто)"
	}
	for _, wl := range WrapPreservingSpaces(noteVal, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl})
	}
	if m.ErrorMessage != "" {
		lines = append(lines, styledLine{})
		for _, wl := range WrapText("! "+SanitizeInline(m.ErrorMessage), max(10, width-2)) {
			lines = append(lines, styledLine{text: " " + wl, style: ansiBoldRed})
		}
	}
	return lines
}

func appendWriteConfirmLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	lines = append(lines, styledLine{},
		styledLine{text: " ПОДТВЕРЖДЕНИЕ ОТПРАВКИ — проверьте точные параметры:", style: ansiBoldYel},
		styledLine{text: "  [y / Enter] Подтвердить и отправить   ·   [Esc] Назад без отправки", style: ansiBoldCyn},
		styledLine{text: fmt.Sprintf("  Запрос: %s", m.RequestID)},
	)
	if m.Kind == WriteKindFollowUp || m.Kind == WriteKindSwitchExecutor {
		return appendKanbanActionConfirmLines(lines, m, width, sec)
	}
	if m.Kind == WriteKindAnswerDecision && m.Decision != nil {
		choice := ""
		if m.SelectedOptionIdx >= 0 && m.SelectedOptionIdx < len(m.Decision.Options) {
			choice = FormatExactRepr(m.Decision.Options[m.SelectedOptionIdx], sec)
		}
		lines = append(lines, styledLine{text: fmt.Sprintf("  Вопрос: %s", m.DecisionID)})
		if m.Decision.Scope != "" {
			lines = appendWrappedSection(lines, "Область решения:", m.Decision.Scope, width, "", sec)
		}
		lines = append(lines, styledLine{text: "  Выбранный вариант:", style: ansiBoldGrn})
		for _, wl := range WrapPreservingSpaces(choice, max(10, width-4)) {
			lines = append(lines, styledLine{text: "    " + wl, style: ansiBoldGrn})
		}
		return lines
	}
	lines = append(lines,
		styledLine{text: fmt.Sprintf("  Действие: %s · ожидаемая версия: v%d", m.PlanAction, m.ExpectedVersion), style: ansiBoldGrn},
	)
	if m.Kind == WriteKindResearchRetry && m.ExpectedBlockID != "" {
		lines = append(lines, styledLine{text: fmt.Sprintf("  Идентификатор блокировки: %s", m.ExpectedBlockID)})
	}
	if strings.TrimSpace(m.Note) != "" {
		lines = appendExactSection(lines, "Комментарий:", strings.TrimSpace(m.Note), width, "", sec)
	}
	return lines
}

func appendWriteConflictLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{
		text:  " ! " + SanitizeInline(RedactSecret(m.ErrorMessage, sec)),
		style: ansiBoldRed,
	})
	if m.StatusMessage != "" {
		safeStatus := SanitizeInline(RedactSecret(m.StatusMessage, sec))
		for _, wl := range WrapText(safeStatus, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
	}
	if strings.TrimSpace(m.Note) != "" {
		lines = appendExactSection(lines, "Сохранённый черновик комментария:", strings.TrimSpace(m.Note), width, ansiCyan, sec)
	}
	actionLine := "  [r / Enter] Продолжить с актуальной версией (без автоприменения)   ·   [Esc] Закрыть"
	if m.ConflictReloadPending {
		actionLine = "  Ожидание перечитывания актуального состояния…   ·   [Esc] Закрыть"
	} else if !m.ConflictReloadSucceeded {
		actionLine = "  [r / Enter] Повторить загрузку актуального состояния   ·   [Esc] Закрыть"
	}
	lines = append(lines, styledLine{}, styledLine{text: actionLine, style: ansiBoldCyn})
	return lines
}

func appendWriteUncertainLines(lines []styledLine, m *WriteModalState, width int) []styledLine {
	lines = append(lines, styledLine{},
		styledLine{text: " УТОЧНЯЕМ РЕЗУЛЬТАТ — исход отправки неизвестен", style: ansiBoldYel},
		styledLine{text: "  Причина: " + SanitizeInline(m.ErrorMessage), style: ansiYellow},
		styledLine{text: "  Ключ квитанции: " + m.IdempotencyKey, style: ansiDim},
	)
	for _, wl := range WrapText(m.StatusMessage, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl})
	}
	lines = append(lines, styledLine{},
		styledLine{text: "  [r / Enter] Сверить состояние по квитанции   ·   [Esc] Закрыть без повтора", style: ansiBoldCyn},
	)
	return lines
}

func appendWriteRetryConfirmLines(lines []styledLine, m *WriteModalState, width int) []styledLine {
	lines = append(lines, styledLine{},
		styledLine{text: " КВИТАНЦИЯ НЕ НАЙДЕНА — операция не записана на сервере", style: ansiBoldYel},
		styledLine{text: "  Прежний ключ идемпотентности: " + m.IdempotencyKey, style: ansiDim},
	)
	for _, wl := range WrapText(m.StatusMessage, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl})
	}
	lines = append(lines, styledLine{},
		styledLine{text: "  [y / Enter] Повторить отправку с тем же ключом   ·   [Esc] Отменить", style: ansiBoldCyn},
	)
	return lines
}

func formatWriteModalFooter(m *WriteModalState, width int) string {
	var text string
	if m == nil {
		text = " Esc назад"
	} else {
		switch m.Stage {
		case WriteStageSelect:
			switch {
			case m.EditingNote:
				text = " Ввод комментария · Enter/Esc завершить ввод · Backspace удалить"
			case m.Kind == WriteKindFollowUp:
				text = " e редактировать текст · Enter к подтверждению · Esc отмена"
			case m.Kind == WriteKindSwitchExecutor:
				text = " ↑/↓ или 1..9 профиль · PgUp/Dn прокрутка · Enter к подтверждению · Esc отмена"
			case m.Kind == WriteKindAnswerDecision:
				text = " ↑/↓ или 1..9 вариант · PgUp/Dn прокрутка · Enter к подтверждению · Esc отмена"
			default:
				_, keyRange := planModalOptions(m.Kind)
				text = fmt.Sprintf(" ↑/↓ или %s действие · e комментарий · PgUp/Dn прокрутка · Enter к подтверждению · Esc отмена", keyRange)
			}
		case WriteStageConfirm:
			text = " y/Enter подтвердить отправку · ↑/↓ прокрутка · Esc назад без отправки"
		case WriteStageUncertain:
			text = " r/Enter сверить по квитанции · Esc закрыть без повтора"
		case WriteStageRetryConfirm:
			text = " y/Enter повторить с тем же ключом · Esc отменить"
		case WriteStageConflict:
			text = " r/Enter к актуальной версии (черновик сохранён) · Esc закрыть"
		default:
			text = " Enter/Esc вернуться · Ctrl+C выход"
		}
	}
	return Truncate(text, width)
}
