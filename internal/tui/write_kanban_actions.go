package tui

import (
	"context"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// GetACPProfiles reads the safe trusted ACP profile catalog from arteld.
func (c *Client) GetACPProfiles(ctx context.Context) (app.ACPProfileCatalogResponse, error) {
	var out app.ACPProfileCatalogResponse
	if err := c.getJSON(ctx, "/v1/acp/profiles", &out); err != nil {
		return app.ACPProfileCatalogResponse{}, err
	}
	return out, nil
}

// CreateFollowUp creates a follow-up request from a completed parent request.
// Physically blocked unless the client was started with --write.
func (c *Client) CreateFollowUp(ctx context.Context, requestID, idempotencyKey, goal string) (domain.FollowUpCreateResult, error) {
	if !isCanonicalUUID(requestID) {
		return domain.FollowUpCreateResult{}, &WriteHTTPStatusError{StatusCode: 400, Code: "invalid", Message: "некорректный идентификатор запроса"}
	}
	var out domain.FollowUpCreateResult
	err := c.postJSONWithKey(ctx, "/acp/v1/requests/"+requestID+"/follow-up", idempotencyKey, map[string]any{
		"goal": goal,
	}, &out)
	return out, err
}

// SwitchRequestExecutor switches the ACP executor profile for a card or role
// and optionally unblocks a matching active ACP block_event_id.
// Physically blocked unless the client was started with --write.
func (c *Client) SwitchRequestExecutor(ctx context.Context, requestID, idempotencyKey string, in domain.SwitchExecutorInput) (domain.SwitchExecutorResult, error) {
	if !isCanonicalUUID(requestID) {
		return domain.SwitchExecutorResult{}, &WriteHTTPStatusError{StatusCode: 400, Code: "invalid", Message: "некорректный идентификатор запроса"}
	}
	var out domain.SwitchExecutorResult
	err := c.postJSONWithKey(ctx, "/acp/v1/requests/"+requestID+"/switch-executor", idempotencyKey, in, &out)
	return out, err
}

// openWriteModalForFollowUp opens ViewConfirmWrite strictly for a completed
// (done) request to create a follow-up. Non-done requests are ignored (0 POST).
func (s *State) openWriteModalForFollowUp(requestID, projectName, requestGoal string) Action {
	if !s.WriteEnabled || requestID == "" {
		return Action{Kind: ActionNone}
	}
	s.writeOpSeq++
	m := &WriteModalState{
		OpSeq:       s.writeOpSeq,
		LoadGen:     1,
		Stage:       WriteStageLoading,
		Kind:        WriteKindFollowUp,
		RequestID:   requestID,
		ProjectName: projectName,
		RequestGoal: requestGoal,
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewConfirmWrite, WriteModal: m})
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
}

// openWriteModalForSwitchExecutor opens ViewConfirmWrite for one concrete
// card or cardless request to switch its ACP executor profile.
func (s *State) openWriteModalForSwitchExecutor(task store.KanbanTaskItem) Action {
	if !s.WriteEnabled || task.RequestID == "" || domain.IsRequestClosed(task.RequestState) || task.UnknownProtocol {
		return Action{Kind: ActionNone}
	}
	targetCardID := ""
	targetRole := ""
	switch {
	case task.CardID != nil && *task.CardID != "":
		targetCardID = *task.CardID
	case task.ExecutionMode == domain.ExecutionModeDirect:
		targetRole = domain.ExecutorRoleDeveloper
	default:
		targetRole = domain.ExecutorRoleCoordinator
	}
	s.writeOpSeq++
	m := &WriteModalState{
		OpSeq:        s.writeOpSeq,
		LoadGen:      1,
		Stage:        WriteStageLoading,
		Kind:         WriteKindSwitchExecutor,
		RequestID:    task.RequestID,
		ProjectName:  task.ProjectName,
		RequestGoal:  task.RequestGoal,
		TargetCardID: targetCardID,
		TargetRole:   targetRole,
	}
	s.Views = append(s.Views, ViewFrame{Kind: ViewConfirmWrite, WriteModal: m})
	return Action{Kind: ActionLoadWriteTarget, WriteOpSeq: m.OpSeq, WriteLoadGen: m.LoadGen}
}

func (r *runner) loadFollowUpOrSwitchTarget(ctx context.Context, opSeq, loadGen uint64, m WriteModalState, req domain.Request) WriteLoadResult {
	if m.Kind == WriteKindFollowUp {
		return WriteLoadResult{
			OpSeq:         opSeq,
			LoadGen:       loadGen,
			RequestState:  req.State,
			RequestGoal:   req.Goal,
			RequestResult: req.Result,
		}
	}
	cat, err := r.client.GetACPProfiles(ctx)
	if err != nil {
		return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: err}
	}
	participant := m.TargetCardID
	if participant == "" {
		participant = domain.Coordinator
		if m.TargetRole == domain.ExecutorRoleDeveloper {
			participant = domain.ExecutorRoleDeveloper
		}
	}
	blockEventID := ""
	blocked, bErr := r.hasActiveACPBlock(ctx, req.ID, participant)
	if bErr != nil {
		return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: bErr}
	}
	if blocked {
		evID, evErr := r.lookupLatestACPBlockEventID(ctx, req.ID, participant)
		if evErr != nil {
			return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: evErr}
		}
		if evID == "" {
			return WriteLoadResult{OpSeq: opSeq, LoadGen: loadGen, Err: fmt.Errorf("не удалось определить активный ACP block_event_id для участника %s", participant)}
		}
		blockEventID = evID
	}
	return WriteLoadResult{
		OpSeq:              opSeq,
		LoadGen:            loadGen,
		RequestState:       req.State,
		RequestGoal:        req.Goal,
		Profiles:           cat.Profiles,
		ActiveBlockEventID: blockEventID,
	}
}

func (r *runner) hasActiveACPBlock(ctx context.Context, requestID, participant string) (bool, error) {
	openAfter := ""
	for range 20 {
		ov, err := r.client.GetOverview(ctx, OverviewFetchParams{OpenAfter: openAfter})
		if err != nil {
			return false, err
		}
		for _, b := range ov.Blockers {
			if b.RequestID == requestID && b.Participant == participant && b.BlockSource == domain.RequestBlockSourceACP {
				return true, nil
			}
		}
		if !ov.OpenTruncated || ov.OpenNextAfter == "" || ov.OpenNextAfter == openAfter {
			return false, nil
		}
		openAfter = ov.OpenNextAfter
	}
	return false, fmt.Errorf("не удалось прочитать полный список блокировок (превышен лимит страниц overview)")
}

func (r *runner) lookupLatestACPBlockEventID(ctx context.Context, requestID, participant string) (string, error) {
	latest := ""
	after := int64(0)
	for range 20 {
		var page store.RequestEventPage
		path := fmt.Sprintf("/acp/v1/events?request_id=%s&after=%d&limit=500", requestID, after)
		if err := r.client.getJSON(ctx, path, &page); err != nil {
			return "", err
		}
		for _, ev := range page.Events {
			if ev.Participant != participant {
				continue
			}
			if ev.Kind == domain.RequestEventWorkBlocked && ev.BlockSource == domain.RequestBlockSourceACP {
				latest = ev.EventID
			}
		}
		if !page.HasMore || page.NextAfter <= after {
			return latest, nil
		}
		after = page.NextAfter
	}
	return "", fmt.Errorf("история событий запроса превысила лимит пагинации при поиске block_event_id")
}

func (s *State) applyKanbanActionWriteLoad(m *WriteModalState, res WriteLoadResult, prevStage WriteModalStage) {
	if m.Kind == WriteKindFollowUp {
		if res.RequestState != "done" || res.RequestResult == nil || res.RequestResult.Revision == "" {
			m.ConflictReloadPending = false
			m.ConflictReloadSucceeded = false
			m.Stage = WriteStageConflict
			m.ErrorMessage = "Follow-up доступен только для завершённой (done) задачи с проверенной ревизией."
			m.StatusMessage = "Текущее состояние: " + requestStateRU(res.RequestState) + " (POST не отправлялся)."
			if m.Stage != prevStage {
				s.resetWriteModalScroll(m.OpSeq)
			}
			return
		}
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		if prevStage == WriteStageConflict {
			m.StatusMessage = "Актуальное состояние перечитано. Нажмите Enter, чтобы отредактировать задачу, или Esc для выхода."
			return
		}
		m.Stage = WriteStageSelect
		m.EditingNote = true
		m.ErrorMessage = ""
		m.StatusMessage = ""
		if m.Stage != prevStage {
			s.resetWriteModalScroll(m.OpSeq)
		}
		return
	}
	// WriteKindSwitchExecutor
	if res.RequestState != "todo" && res.RequestState != "in_progress" {
		m.ConflictReloadPending = false
		m.ConflictReloadSucceeded = true
		m.RequestClosed = true
		m.Stage = WriteStageConflict
		m.ErrorMessage = "Запрос уже закрыт (" + requestStateRU(res.RequestState) + ") — переключение исполнителя невозможно."
		m.StatusMessage = "POST не отправлялся."
		if m.Stage != prevStage {
			s.resetWriteModalScroll(m.OpSeq)
		}
		return
	}
	m.SwitchProfiles = append([]acp.SafeRoleProfileSummary(nil), res.Profiles...)
	if len(m.SwitchProfiles) == 0 {
		m.Stage = WriteStageError
		m.ErrorMessage = "В arteld нет загруженных ACP-профилей для переключения."
		s.resetWriteModalScroll(m.OpSeq)
		return
	}
	// On initial load, seed TargetBlockEventID; on conflict reload, NEVER silently
	// overwrite a previously frozen block ID without explicit user review (#632).
	if prevStage == WriteStageLoading {
		m.TargetBlockEventID = res.ActiveBlockEventID
		m.SwitchBlockChanged = false
	}
	m.ConflictReloadPending = false
	m.ConflictReloadSucceeded = true
	if prevStage == WriteStageConflict {
		if res.ActiveBlockEventID != m.TargetBlockEventID {
			m.SwitchBlockChanged = true
			if res.ActiveBlockEventID != "" {
				m.StatusMessage = "Блокировка изменилась (новый block_event_id " + ShortID(res.ActiveBlockEventID) + ") — автоматическое снятие нового блока запрещено. Закройте окно (Esc) и откройте заново после проверки."
			} else {
				m.StatusMessage = "Активная блокировка снята или изменилась — закройте окно (Esc) и откройте заново."
			}
		} else {
			m.SwitchBlockChanged = false
			m.StatusMessage = "Актуальное состояние перечитано (блок прежний). Нажмите Enter, чтобы выбрать профиль заново, или Esc для выхода."
		}
		return
	}
	if m.SelectedOptionIdx >= len(m.SwitchProfiles) {
		m.SelectedOptionIdx = 0
	}
	m.Stage = WriteStageSelect
	m.ErrorMessage = ""
	m.StatusMessage = ""
	s.resetWriteModalScroll(m.OpSeq)
}

func (s *State) handleSelectFollowUpKey(cur *ViewFrame, m *WriteModalState, k Key) Action {
	if matchRune(k, "eEуУ") {
		m.EditingNote = true
		m.ErrorMessage = ""
		return Action{Kind: ActionNone}
	}
	if k.Code == KeyEnter {
		if strings.TrimSpace(m.Note) == "" {
			m.ErrorMessage = "Введите текст задачи follow-up (нажмите e для ввода)."
			return Action{Kind: ActionNone}
		}
		m.ErrorMessage = ""
		m.Stage = WriteStageConfirm
		cur.Scroll = 0
		cur.scrollToEnd = false
	}
	return Action{Kind: ActionNone}
}

func (s *State) handleSelectSwitchExecutorKey(cur *ViewFrame, m *WriteModalState, k Key) Action {
	n := len(m.SwitchProfiles)
	if n == 0 {
		return Action{Kind: ActionNone}
	}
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

func appendKanbanActionSelectLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	if m.Kind == WriteKindFollowUp {
		noteLabel := " Текст follow-up (нажмите e для ввода, Enter — подтверждение):"
		if m.EditingNote {
			noteLabel = " Ввод текста follow-up (Enter/Esc завершить ввод):"
		}
		lines = append(lines, styledLine{}, styledLine{text: noteLabel, style: ansiBoldCyn})
		val := SanitizePreservingSpaces(RedactSecret(m.Note, sec))
		if m.EditingNote {
			val += "▌"
		} else if val == "" {
			val = "(пусто)"
		}
		for _, wl := range WrapPreservingSpaces(val, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl})
		}
		if m.ErrorMessage != "" {
			lines = append(lines, styledLine{}, styledLine{text: " ! " + SanitizeInline(m.ErrorMessage), style: ansiBoldRed})
		}
		return lines
	}
	// WriteKindSwitchExecutor
	scopeDesc := "роль: " + m.TargetRole
	if m.TargetCardID != "" {
		scopeDesc = "карточка: " + ShortID(m.TargetCardID)
	}
	lines = append(lines, styledLine{}, styledLine{text: " Цель переключения: " + scopeDesc, style: ansiCyan})
	if m.TargetBlockEventID != "" {
		lines = append(lines, styledLine{text: " Зафиксированный ACP block_event_id: " + ShortID(m.TargetBlockEventID), style: ansiYellow})
	}
	lines = append(lines, styledLine{}, styledLine{text: " Выберите ACP-профиль (↑/↓ или 1..9, Enter — подтверждение):", style: ansiBoldCyn})
	for i, p := range m.SwitchProfiles {
		pfx := fmt.Sprintf("  %d. ", i+1)
		st := ""
		if i == m.SelectedOptionIdx {
			pfx = fmt.Sprintf("> %d. ", i+1)
			st = ansiReverse
		}
		lines = append(lines, styledLine{
			text:  fmt.Sprintf("%s%s (digest %s)", pfx, SanitizeInline(p.Name), ShortID(p.Version)),
			style: st,
		})
	}
	return lines
}

func appendKanbanActionConfirmLines(lines []styledLine, m *WriteModalState, width int, sec string) []styledLine {
	if m.Kind == WriteKindFollowUp {
		lines = append(lines, styledLine{text: "  Действие: создать follow-up от завершённой задачи (POST /follow-up)", style: ansiBoldGrn})
		lines = appendExactSection(lines, "Цель follow-up:", strings.TrimSpace(m.Note), width, "", sec)
		return lines
	}
	scopeDesc := "role=" + m.TargetRole
	if m.TargetCardID != "" {
		scopeDesc = "card=" + m.TargetCardID
	}
	profName, profVer := "", ""
	if m.SelectedOptionIdx >= 0 && m.SelectedOptionIdx < len(m.SwitchProfiles) {
		profName = m.SwitchProfiles[m.SelectedOptionIdx].Name
		profVer = m.SwitchProfiles[m.SelectedOptionIdx].Version
	}
	lines = append(lines, styledLine{text: "  Действие: switch-executor (переключение ACP-исполнителя)", style: ansiBoldGrn})
	for _, wl := range WrapText("Цель: "+scopeDesc, max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl})
	}
	for _, wl := range WrapText("Профиль: "+SanitizeInline(profName), max(10, width-2)) {
		lines = append(lines, styledLine{text: "  " + wl, style: ansiBoldGrn})
	}
	if profVer != "" {
		for _, wl := range WrapText("Digest: "+profVer, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiDim})
		}
	}
	if m.TargetBlockEventID != "" {
		for _, wl := range WrapText("Ожидаемый ACP block_event_id: "+m.TargetBlockEventID, max(10, width-2)) {
			lines = append(lines, styledLine{text: "  " + wl, style: ansiYellow})
		}
	}
	return lines
}
