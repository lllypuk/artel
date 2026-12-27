package tui

import (
	"fmt"
	"strings"
	"unicode"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// WriteActionKind classifies the owner mutation being confirmed in ViewConfirmWrite.
type WriteActionKind string

const (
	WriteKindAnswerDecision WriteActionKind = "answer_decision"
	WriteKindPlanDecision   WriteActionKind = "plan_decision"
	WriteKindResearchRetry  WriteActionKind = "research_retry"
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

// WriteModalState holds an immutable snapshot of the targeted write operation.
// Background snapshot/kanban refreshes NEVER mutate its target identifiers,
// version, block ID, chosen payload, or IdempotencyKey.
type WriteModalState struct {
	OpSeq uint64
	Stage WriteModalStage
	Kind  WriteActionKind

	// Frozen target identity captured when opening the modal.
	RequestID       string
	ProjectName     string
	RequestGoal     string
	DecisionID      string
	ExpectedVersion int64
	ExpectedBlockID string

	// Loaded target detail for user inspection.
	Decision     *domain.RequestDecision
	PlanApproval *domain.RequestPlanApproval
	Proposal     *domain.RequestProposal

	// Draft input controlled strictly by user keystrokes.
	SelectedOptionIdx int
	PlanAction        string // "approve" | "revise" | "reject" | "retry"
	Note              string
	EditingNote       bool

	// Immutable submission payload locked at Confirm (reused verbatim on retry
	// after receipt verification; NEVER regenerated while uncertain).
	IdempotencyKey     string
	FrozenMethod       string
	FrozenPath         string
	FrozenChoice       string
	FrozenPlanDecision string
	FrozenNote         string
	FrozenVersion      int64
	FrozenBlockID      string

	StatusMessage   string
	ErrorMessage    string
	ReceiptChecking bool
}

// WriteLoadResult carries the fresh target details loaded for ViewConfirmWrite.
type WriteLoadResult struct {
	OpSeq        uint64
	Decision     *domain.RequestDecision
	PlanApproval *domain.RequestPlanApproval
	Proposal     *domain.RequestProposal
	RequestGoal  string
	Err          error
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

func (s *State) openWriteModalForInboxItem(item InboxItem) Action {
	if !s.WriteEnabled {
		return Action{Kind: ActionNone}
	}
	switch item.Kind {
	case InboxQuestion:
		return s.openWriteModalForDecision(item.RequestID, item.ProjectName, item.RequestGoal, item.DecisionID, nil)
	case InboxPlanApproval:
		return s.openWriteModalForPlan(item.RequestID, item.ProjectName, item.RequestGoal, WriteKindPlanDecision, item.PlanApproval)
	case InboxPlanBlocked:
		return s.openWriteModalForPlan(item.RequestID, item.ProjectName, item.RequestGoal, WriteKindResearchRetry, item.PlanApproval)
	default:
		return Action{Kind: ActionNone}
	}
}

func (s *State) openWriteModalForDecision(requestID, projectName, requestGoal, decisionID string, preloaded *domain.RequestDecision) Action {
	if !s.WriteEnabled || requestID == "" || decisionID == "" {
		return Action{Kind: ActionNone}
	}
	s.writeOpSeq++
	m := &WriteModalState{
		OpSeq:       s.writeOpSeq,
		Stage:       WriteStageLoading,
		Kind:        WriteKindAnswerDecision,
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: requestGoal,
		DecisionID:  decisionID,
	}
	if preloaded != nil {
		dCopy := *preloaded
		m.Decision = &dCopy
		m.selectRecommendedOption()
		if dCopy.Choice != "" {
			m.Stage = WriteStageConflict
			m.ErrorMessage = "На этот вопрос уже записан ответ."
		} else {
			m.Stage = WriteStageSelect
		}
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewConfirmWrite, WriteModal: m})
	if m.Stage == WriteStageLoading {
		return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq}
	}
	return Action{Kind: ActionNone}
}

func (s *State) openWriteModalForPlan(requestID, projectName, requestGoal string, kind WriteActionKind, pa *domain.RequestPlanApproval) Action {
	if !s.WriteEnabled || requestID == "" {
		return Action{Kind: ActionNone}
	}
	s.writeOpSeq++
	m := &WriteModalState{
		OpSeq:       s.writeOpSeq,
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
		m.ExpectedBlockID = paCopy.BlockID
	}
	if kind == WriteKindResearchRetry {
		m.PlanAction = "retry"
	} else {
		m.PlanAction = domain.PlanDecisionApprove
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewConfirmWrite, WriteModal: m})
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq}
}

func (s *State) openWriteModalForRequest(requestID, projectName, requestGoal string, pa *domain.RequestPlanApproval) Action {
	if !s.WriteEnabled || requestID == "" {
		return Action{Kind: ActionNone}
	}
	// Prefer open owner question on this request if one exists in live snapshot.
	for _, a := range s.Snapshot.Attention {
		if a.Kind == AttentionQuestion && a.RequestID == requestID && a.DecisionID != "" {
			return s.openWriteModalForDecision(requestID, projectName, requestGoal, a.DecisionID, a.Decision)
		}
	}
	if pa == nil {
		if row, ok := s.findRequestRow(requestID); ok && row.PlanApproval != nil {
			pa = row.PlanApproval
		}
	}
	if pa != nil && pa.Required {
		switch pa.Status {
		case domain.PlanApprovalAwaitingApproval:
			return s.openWriteModalForPlan(requestID, projectName, requestGoal, WriteKindPlanDecision, pa)
		case domain.PlanApprovalResearchBlocked:
			return s.openWriteModalForPlan(requestID, projectName, requestGoal, WriteKindResearchRetry, pa)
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

// ApplyWriteLoadResult updates the top WriteModalState if its OpSeq matches.
// Preserves user's Note draft across conflict reloads without auto-applying.
func (s *State) ApplyWriteLoadResult(res WriteLoadResult) {
	m := s.findWriteModal(res.OpSeq)
	if m == nil {
		return
	}
	if res.RequestGoal != "" && m.RequestGoal == "" {
		m.RequestGoal = res.RequestGoal
	}
	if res.Err != nil {
		if m.Stage == WriteStageConflict {
			m.StatusMessage = "Не удалось перечитать актуальное состояние: " + res.Err.Error()
			return
		}
		m.Stage = WriteStageError
		m.ErrorMessage = "Не удалось загрузить данные цели: " + res.Err.Error()
		return
	}
	if m.Kind == WriteKindAnswerDecision {
		m.applyLoadedDecision(res.Decision)
		return
	}
	m.applyLoadedPlan(res.PlanApproval, res.Proposal)
}

func (m *WriteModalState) applyLoadedDecision(dec *domain.RequestDecision) {
	if dec == nil {
		m.Stage = WriteStageError
		m.ErrorMessage = "Вопрос не найден в журнале запроса."
		return
	}
	dCopy := *dec
	m.Decision = &dCopy
	if dCopy.Choice != "" {
		m.Stage = WriteStageConflict
		if m.ErrorMessage == "" {
			m.ErrorMessage = "На этот вопрос уже записан ответ."
		}
		m.StatusMessage = "Актуальное состояние загружено: выбран «" + SanitizeInline(dCopy.Choice) + "»."
		return
	}
	if m.Stage == WriteStageConflict {
		m.StatusMessage = "Вопрос перечитан. Выберите вариант заново — автоприменение отключено."
		return
	}
	m.selectRecommendedOption()
	m.Stage = WriteStageSelect
}

func (m *WriteModalState) applyLoadedPlan(pa *domain.RequestPlanApproval, prop *domain.RequestProposal) {
	if pa == nil || !pa.Required {
		m.Stage = WriteStageError
		m.ErrorMessage = "Для этого запроса согласование плана не активно."
		return
	}
	paCopy := *pa
	m.PlanApproval = &paCopy
	if prop != nil {
		pCopy := *prop
		m.Proposal = &pCopy
	}
	if m.Stage == WriteStageConflict {
		m.ExpectedVersion = paCopy.CurrentProposalVersion
		m.ExpectedBlockID = paCopy.BlockID
		m.StatusMessage = fmt.Sprintf("Актуальное состояние перечитано: %s (v%d). Черновик комментария сохранён, автоприменение отключено.", paCopy.Status, paCopy.CurrentProposalVersion)
		return
	}
	m.ExpectedVersion = paCopy.CurrentProposalVersion
	m.ExpectedBlockID = paCopy.BlockID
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
		m.Stage = WriteStageConflict
		m.ErrorMessage = fmt.Sprintf("Состояние плана изменилось (%s) — действие больше не применимо.", paCopy.Status)
	}
}

// ApplyWriteSubmitResult updates ViewConfirmWrite after one POST attempt.
func (s *State) ApplyWriteSubmitResult(res WriteSubmitResult) Action {
	m := s.findWriteModal(res.OpSeq)
	if m == nil {
		return Action{Kind: ActionNone}
	}
	if res.Err == nil {
		m.Stage = WriteStageDone
		m.ErrorMessage = ""
		m.StatusMessage = "Ответ записан и подтверждён сервером."
		return Action{Kind: ActionRefresh}
	}
	if res.Err == ErrUnauthorized {
		m.Stage = WriteStageError
		m.ErrorMessage = "Ошибка авторизации (HTTP 401): проверьте токен владельца."
		return Action{Kind: ActionNone}
	}
	var wErr *WriteHTTPStatusError
	if errAsWriteHTTP(res.Err, &wErr) {
		if wErr.IsConflict() {
			m.Stage = WriteStageConflict
			m.ErrorMessage = "Конфликт версий (HTTP 409): " + wErr.Message
			m.StatusMessage = "Перечитываем актуальное состояние… Черновик комментария сохранён."
			// Clear locked key so a brand-new user confirmation after reviewing
			// the refreshed state gets its own key (conflict is deterministic).
			m.IdempotencyKey = ""
			return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq}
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

// ApplyWriteReceiptResult handles the read-only GET /acp/v1/receipts/{key} response.
func (s *State) ApplyWriteReceiptResult(res WriteReceiptResult) Action {
	m := s.findWriteModal(res.OpSeq)
	if m == nil {
		return Action{Kind: ActionNone}
	}
	m.ReceiptChecking = false
	if res.Err != nil {
		m.Stage = WriteStageUncertain
		m.StatusMessage = "Сверка квитанции не удалась (" + res.Err.Error() + "). Повторите сверку (r/Enter) или закройте (Esc)."
		return Action{Kind: ActionNone}
	}
	if !res.Receipt.Found {
		m.Stage = WriteStageRetryConfirm
		m.ErrorMessage = ""
		m.StatusMessage = "Квитанция не найдена — операция ещё не записана на сервере. Повторить отправку с тем же ключом?"
		return Action{Kind: ActionNone}
	}
	if res.Receipt.Method != m.FrozenMethod || res.Receipt.Path != m.FrozenPath {
		m.Stage = WriteStageError
		m.ErrorMessage = "Квитанция с этим ключом относится к другой операции — повтор запрещён."
		return Action{Kind: ActionNone}
	}
	if res.Receipt.Status == 0 {
		m.Stage = WriteStageUncertain
		m.StatusMessage = "Уточняем результат: операция ещё выполняется на сервере. Повторите сверку (r/Enter)."
		return Action{Kind: ActionNone}
	}
	if res.Receipt.Status == 200 {
		m.Stage = WriteStageDone
		m.ErrorMessage = ""
		m.StatusMessage = "Подтверждено по квитанции: ответ уже записан на сервере (повтор не требуется)."
		return Action{Kind: ActionRefresh}
	}
	m.Stage = WriteStageConflict
	m.ErrorMessage = fmt.Sprintf("Квитанция зафиксировала отказ сервера (HTTP %d).", res.Receipt.Status)
	m.StatusMessage = "Перечитываем актуальное состояние… Черновик комментария сохранён."
	m.IdempotencyKey = ""
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq}
}

func errAsWriteHTTP(err error, target **WriteHTTPStatusError) bool {
	if err == nil {
		return false
	}
	w, ok := err.(*WriteHTTPStatusError)
	if ok {
		*target = w
		return true
	}
	return false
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
	switch m.Stage {
	case WriteStageLoading:
		if isBackKey(k) {
			s.popView()
			return s.refreshActionForCurrentView()
		}
		return Action{Kind: ActionNone}
	case WriteStageSelect:
		return s.handleWriteSelectKey(m, k)
	case WriteStageConfirm:
		return s.handleWriteConfirmKey(m, k)
	default:
		return s.handleWriteOutcomeStageKey(cur, m, k, pageHeight)
	}
}

func (s *State) handleWriteOutcomeStageKey(cur *ViewFrame, m *WriteModalState, k Key, pageHeight int) Action {
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	switch m.Stage {
	case WriteStageDone, WriteStageError:
		if k.Code == KeyEnter {
			s.popView()
			return s.refreshActionForCurrentView()
		}
		applyDetailScrollKey(cur, k, pageHeight)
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
			return Action{Kind: ActionSubmitWrite, WriteOpSeq: m.OpSeq}
		}
	}
	return Action{Kind: ActionNone}
}

func (s *State) resumeAfterWriteConflict(m *WriteModalState) Action {
	if m.Kind == WriteKindAnswerDecision {
		if m.Decision != nil && m.Decision.Choice == "" {
			m.ErrorMessage = ""
			m.StatusMessage = ""
			m.Stage = WriteStageSelect
			return Action{Kind: ActionNone}
		}
		return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq}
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
			return Action{Kind: ActionNone}
		}
	}
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq}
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
	}
	return Action{Kind: ActionNone}
}

func (s *State) handleWriteSelectKey(m *WriteModalState, k Key) Action {
	if isBackKey(k) {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if m.Kind == WriteKindAnswerDecision {
		return m.handleSelectDecisionKey(k)
	}
	return m.handleSelectPlanKey(k)
}

func (m *WriteModalState) handleSelectDecisionKey(k Key) Action {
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
	}
	return Action{Kind: ActionNone}
}

func (m *WriteModalState) handleSelectPlanKey(k Key) Action {
	if matchRune(k, "eEуУ") {
		m.EditingNote = true
		m.ErrorMessage = ""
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
			if m.PlanAction == domain.PlanDecisionRevise && strings.TrimSpace(m.Note) == "" {
				m.ErrorMessage = "Для доработки (revise) нужен комментарий — нажмите e для ввода."
				return Action{Kind: ActionNone}
			}
			m.ErrorMessage = ""
			m.Stage = WriteStageConfirm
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
		m.ErrorMessage = ""
		m.Stage = WriteStageConfirm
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

func (s *State) handleWriteConfirmKey(m *WriteModalState, k Key) Action {
	if isBackKey(k) {
		m.Stage = WriteStageSelect
		return Action{Kind: ActionNone}
	}
	if matchRune(k, "yYнН") || k.Code == KeyEnter {
		m.lockSubmissionPayload()
		m.Stage = WriteStageSubmitting
		m.StatusMessage = "Отправка подтверждённого ответа в arteld…"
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
		lines = append(lines, styledLine{}, styledLine{text: "  Загрузка актуальных данных цели…", style: ansiYellow})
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
	return sliceScrolledLines(lines, cur, bodyHeight)
}

func writeModalTitleRU(m *WriteModalState) string {
	switch m.Kind {
	case WriteKindAnswerDecision:
		return "Ответ на вопрос " + ShortID(m.DecisionID)
	case WriteKindResearchRetry:
		return fmt.Sprintf("Заблокированное исследование плана (v%d)", m.ExpectedVersion)
	default:
		return fmt.Sprintf("Согласование плана (v%d)", m.ExpectedVersion)
	}
}

func appendWriteSelectLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	if m.Kind == WriteKindAnswerDecision && m.Decision != nil {
		lines = appendWrappedSection(lines, "Вопрос:", m.Decision.Question, width, ansiBold, sec)
		lines = append(lines, styledLine{}, styledLine{text: " Выберите вариант (↑/↓ или 1..9, затем Enter для подтверждения):", style: ansiBoldCyn})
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
			lines = append(lines, styledLine{text: Truncate(prefix+label, width), style: style})
		}
		return lines
	}
	if m.Proposal != nil && m.Proposal.ProposalText != "" {
		lines = appendWrappedSection(lines, fmt.Sprintf("Предложение плана v%d (база %s):", m.Proposal.Version, ShortID(m.Proposal.BaseRevision)), m.Proposal.ProposalText, width, "", sec)
	}
	if m.PlanApproval != nil && m.PlanApproval.BlockReasonCode != "" {
		lines = append(lines, styledLine{}, styledLine{
			text:  " Причина блокировки: " + SanitizeInline(m.PlanApproval.BlockReasonCode) + " · блок " + ShortID(m.ExpectedBlockID),
			style: ansiRed,
		})
	}
	lines = append(lines, styledLine{}, styledLine{text: " Выберите действие (↑/↓ или 1..3, e — комментарий, Enter — к подтверждению):", style: ansiBoldCyn})
	if m.Kind == WriteKindPlanDecision {
		opts := []struct{ key, act, label string }{
			{"1", domain.PlanDecisionApprove, "Одобрить план (approve) — разблокировать запуск координатора"},
			{"2", domain.PlanDecisionRevise, "Отправить на доработку (revise) — требуется комментарий"},
			{"3", domain.PlanDecisionReject, "Отклонить запрос (reject) — терминально закрыть Request"},
		}
		for _, o := range opts {
			p := "  " + o.key + ". "
			st := ""
			if m.PlanAction == o.act {
				p = "> " + o.key + ". "
				st = ansiReverse
			}
			lines = append(lines, styledLine{text: Truncate(p+o.label, width), style: st})
		}
	} else {
		opts := []struct{ key, act, label string }{
			{"1", "retry", "Повторить исследование плана (research-retry)"},
			{"2", domain.PlanDecisionReject, "Отклонить запрос (reject) — терминально закрыть Request"},
		}
		for _, o := range opts {
			p := "  " + o.key + ". "
			st := ""
			if m.PlanAction == o.act {
				p = "> " + o.key + ". "
				st = ansiReverse
			}
			lines = append(lines, styledLine{text: Truncate(p+o.label, width), style: st})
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
	lines = append(lines, styledLine{text: "  " + Truncate(noteVal, max(10, width-2))})
	if m.ErrorMessage != "" {
		lines = append(lines, styledLine{}, styledLine{text: " ! " + SanitizeInline(m.ErrorMessage), style: ansiBoldRed})
	}
	return lines
}

func appendWriteConfirmLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{
		text:  " ПОДТВЕРЖДЕНИЕ ОТПРАВКИ — проверьте точные параметры:",
		style: ansiBoldYel,
	})
	lines = append(lines, styledLine{text: fmt.Sprintf("  Запрос: %s", m.RequestID)})
	if m.Kind == WriteKindAnswerDecision && m.Decision != nil {
		choice := ""
		if m.SelectedOptionIdx >= 0 && m.SelectedOptionIdx < len(m.Decision.Options) {
			choice = FormatExactRepr(m.Decision.Options[m.SelectedOptionIdx], sec)
		}
		lines = append(lines,
			styledLine{text: fmt.Sprintf("  Вопрос: %s", m.DecisionID)},
			styledLine{text: Truncate("  Выбранный вариант: "+choice, width), style: ansiBoldGrn},
		)
	} else {
		lines = append(lines,
			styledLine{text: fmt.Sprintf("  Действие: %s · ожидаемая версия: v%d", m.PlanAction, m.ExpectedVersion), style: ansiBoldGrn},
		)
		if m.Kind == WriteKindResearchRetry && m.PlanAction == "retry" && m.ExpectedBlockID != "" {
			lines = append(lines, styledLine{text: fmt.Sprintf("  Идентификатор блокировки: %s", m.ExpectedBlockID)})
		}
		if strings.TrimSpace(m.Note) != "" {
			lines = appendWrappedSection(lines, "Комментарий:", strings.TrimSpace(m.Note), width, "", sec)
		}
	}
	lines = append(lines, styledLine{},
		styledLine{text: "  [y / Enter] Подтвердить и отправить   ·   [Esc] Назад без отправки", style: ansiBoldCyn},
	)
	return lines
}

func appendWriteConflictLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	lines = append(lines, styledLine{}, styledLine{
		text:  " ! " + SanitizeInline(m.ErrorMessage),
		style: ansiBoldRed,
	})
	if m.StatusMessage != "" {
		for _, wl := range WrapText(m.StatusMessage, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
	}
	if strings.TrimSpace(m.Note) != "" {
		lines = appendWrappedSection(lines, "Сохранённый черновик комментария:", strings.TrimSpace(m.Note), width, ansiCyan, sec)
	}
	lines = append(lines, styledLine{},
		styledLine{text: "  [r / Enter] Продолжить с актуальной версией (без автоприменения)   ·   [Esc] Закрыть", style: ansiBoldCyn},
	)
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
			case m.Kind == WriteKindAnswerDecision:
				text = " ↑/↓ или 1..9 вариант · Enter к подтверждению · Esc отмена"
			default:
				text = " ↑/↓ или 1..3 действие · e комментарий · Enter к подтверждению · Esc отмена"
			}
		case WriteStageConfirm:
			text = " y/Enter подтвердить отправку · Esc назад без отправки"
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
