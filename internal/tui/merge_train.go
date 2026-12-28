package tui

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/lllypuk/artel/internal/domain"
)

// MergeTrainViewMode selects either the queue list or an individual item view.
type MergeTrainViewMode string

const (
	MergeTrainModeQueue MergeTrainViewMode = "queue"
	MergeTrainModeItem  MergeTrainViewMode = "item"
)

// MergeTrainFetchParams identifies a single read-only HTTP fetch for the
// Merge Train screen (either GET /v1/merge-train or GET /acp/v1/merge-train/items/{id}).
type MergeTrainFetchParams struct {
	Mode         MergeTrainViewMode
	ProjectID    string
	TargetBranch string
	ItemID       string
}

func mergeTrainParamsKey(p MergeTrainFetchParams) string {
	return fmt.Sprintf("mt:%s:%s:%s:%s", p.Mode, p.ProjectID, p.TargetBranch, p.ItemID)
}

// MergeTrainUpdate delivers one completed read-only merge train fetch back to State.
type MergeTrainUpdate struct {
	QueryKey  string
	Mode      MergeTrainViewMode
	Queue     *domain.MergeTrainQueueView
	Detail    *domain.MergeTrainItemDetail
	FetchedAt time.Time
	Err       error
}

// MergeTrainViewState holds the strictly read-only state of the Merge Train screen.
type MergeTrainViewState struct {
	Mode         MergeTrainViewMode
	ProjectID    string
	ProjectName  string
	TargetBranch string
	SelectedID   string
	SelectedIdx  int
	Queue        *domain.MergeTrainQueueView
	Detail       *domain.MergeTrainItemDetail
	Loading      bool
	Stale        bool
	LoadError    string
	RefreshError string
	FetchedAt    time.Time
	ActiveQuery  string
	LoadedQuery  string
}

func (m *MergeTrainViewState) fetchParams() MergeTrainFetchParams {
	if m.Mode == MergeTrainModeItem && m.SelectedID != "" {
		return MergeTrainFetchParams{
			Mode:   MergeTrainModeItem,
			ItemID: m.SelectedID,
		}
	}
	return MergeTrainFetchParams{
		Mode:         MergeTrainModeQueue,
		ProjectID:    m.ProjectID,
		TargetBranch: m.TargetBranch,
	}
}

func (m *MergeTrainViewState) queryKey() string {
	return mergeTrainParamsKey(m.fetchParams())
}

func (m *MergeTrainViewState) fetchAction() Action {
	p := m.fetchParams()
	return Action{
		Kind:             ActionFetchDetail,
		View:             ViewMergeTrain,
		ProjectID:        p.ProjectID,
		MergeTrainParams: &p,
	}
}

func (m *MergeTrainViewState) hasLoadedDetail() bool {
	return m.Detail != nil && m.Detail.Item.ID == m.SelectedID
}

func (m *MergeTrainViewState) reconcileSelection() {
	if m.Queue == nil || len(m.Queue.Items) == 0 {
		m.SelectedIdx = 0
		if m.Mode == MergeTrainModeQueue {
			m.SelectedID = ""
		}
		return
	}
	if m.SelectedID != "" {
		for i, it := range m.Queue.Items {
			if it.ID == m.SelectedID {
				m.SelectedIdx = i
				return
			}
		}
	}
	if m.SelectedIdx < 0 {
		m.SelectedIdx = 0
	}
	if m.SelectedIdx >= len(m.Queue.Items) {
		m.SelectedIdx = len(m.Queue.Items) - 1
	}
	m.SelectedID = m.Queue.Items[m.SelectedIdx].ID
}

func (s *State) openMergeTrainView(projectID string) Action {
	projName := ""
	if projectID != "" {
		projName = kanbanProjectName(s, nil, projectID)
	}
	mt := &MergeTrainViewState{
		Mode:        MergeTrainModeQueue,
		ProjectID:   projectID,
		ProjectName: projName,
		Loading:     true,
	}
	mt.ActiveQuery = mt.queryKey()
	s.Views = append(s.Views, ViewFrame{
		Kind:       ViewMergeTrain,
		MergeTrain: mt,
	})
	return mt.fetchAction()
}

func (s *State) underlyingMergeTrainState() *MergeTrainViewState {
	for i := len(s.Views) - 1; i >= 0; i-- {
		if s.Views[i].Kind == ViewMergeTrain && s.Views[i].MergeTrain != nil {
			return s.Views[i].MergeTrain
		}
		if s.Views[i].Kind != ViewHelp {
			return nil
		}
	}
	return nil
}

// ApplyMergeTrain updates the active MergeTrainViewState in place without
// wiping previously rendered data on transient refresh failures.
func (s *State) ApplyMergeTrain(upd MergeTrainUpdate) {
	m := s.underlyingMergeTrainState()
	if m == nil {
		return
	}
	if m.ActiveQuery != "" && upd.QueryKey != "" && m.ActiveQuery != upd.QueryKey {
		return
	}
	m.Loading = false
	if upd.Err != nil {
		msg := mergeTrainErrText(upd.Err)
		if (upd.Mode == MergeTrainModeQueue && m.Queue != nil) ||
			(upd.Mode == MergeTrainModeItem && m.hasLoadedDetail()) {
			m.RefreshError = msg
			m.Stale = true
		} else {
			m.LoadError = msg
			m.RefreshError = ""
		}
		return
	}
	m.FetchedAt = upd.FetchedAt
	m.LoadedQuery = upd.QueryKey
	m.Stale = false
	m.LoadError = ""
	m.RefreshError = ""
	switch upd.Mode {
	case MergeTrainModeQueue:
		if upd.Queue != nil {
			qCopy := *upd.Queue
			m.Queue = &qCopy
			m.reconcileSelection()
		}
	case MergeTrainModeItem:
		if upd.Detail != nil {
			dCopy := *upd.Detail
			m.Detail = &dCopy
		}
	}
}

func mergeTrainErrText(err error) string {
	switch err {
	case ErrUnauthorized:
		return "Ошибка авторизации (HTTP 401): проверьте --token-file"
	case ErrResponseTooLarge:
		return "Ответ очереди MR превысил допустимый размер (HTTP 413)"
	case ErrNotFound:
		return "Элемент очереди MR не найден (HTTP 404)"
	default:
		return "Не удалось загрузить очередь MR с arteld (нажмите r для повтора или Esc назад)"
	}
}

func (s *State) handleMergeTrainKey(k Key, pageHeight int) Action {
	cur := s.CurrentView()
	m := cur.MergeTrain
	if m == nil {
		s.popView()
		return s.refreshActionForCurrentView()
	}
	if isBackKey(k) {
		return s.handleMergeTrainBack(cur, m)
	}
	if m.Mode == MergeTrainModeItem {
		return s.handleMergeTrainItemKey(cur, m, k, pageHeight)
	}
	return s.handleMergeTrainQueueKey(cur, m, k, pageHeight)
}

func (s *State) handleMergeTrainBack(cur *ViewFrame, m *MergeTrainViewState) Action {
	if m.Mode == MergeTrainModeItem {
		m.Mode = MergeTrainModeQueue
		m.Detail = nil
		m.LoadError = ""
		m.RefreshError = ""
		cur.Scroll = 0
		m.Loading = true
		m.ActiveQuery = m.queryKey()
		return m.fetchAction()
	}
	s.popView()
	return s.refreshActionForCurrentView()
}

func (s *State) handleMergeTrainQueueKey(cur *ViewFrame, m *MergeTrainViewState, k Key, pageHeight int) Action {
	if matchRune(k, "fFpPаАзЗ]") {
		return s.cycleMergeTrainProject(cur, m, 1)
	}
	if matchRune(k, "[") {
		return s.cycleMergeTrainProject(cur, m, -1)
	}
	if k.Code == KeyEnter {
		return m.openSelectedItem(cur)
	}
	if m.Queue == nil || len(m.Queue.Items) == 0 {
		applyDetailScrollKey(cur, k, pageHeight)
		return Action{Kind: ActionNone}
	}
	m.moveQueueSelection(k, max(1, pageHeight-6))
	return Action{Kind: ActionNone}
}

func (s *State) handleMergeTrainItemKey(cur *ViewFrame, m *MergeTrainViewState, k Key, pageHeight int) Action {
	if k.Code == KeyEnter && m.Detail != nil && m.Detail.Item.CurrentRequestID != "" {
		reqID := m.Detail.Item.CurrentRequestID
		pName := kanbanProjectName(s, nil, m.Detail.Item.ProjectID)
		if pName == "Все" {
			pName = ""
		}
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewRequest,
			Request: &RequestDetail{
				RequestID:   reqID,
				ProjectName: pName,
			},
		})
		return Action{Kind: ActionFetchDetail, View: ViewRequest, RequestID: reqID}
	}
	applyDetailScrollKey(cur, k, pageHeight)
	return Action{Kind: ActionNone}
}

func (m *MergeTrainViewState) openSelectedItem(cur *ViewFrame) Action {
	if m.Queue == nil || len(m.Queue.Items) == 0 {
		return Action{Kind: ActionNone}
	}
	m.reconcileSelection()
	item := m.Queue.Items[m.SelectedIdx]
	m.Mode = MergeTrainModeItem
	m.SelectedID = item.ID
	m.Detail = nil
	m.LoadError = ""
	m.RefreshError = ""
	cur.Scroll = 0
	m.Loading = true
	m.ActiveQuery = m.queryKey()
	return m.fetchAction()
}

func (m *MergeTrainViewState) moveQueueSelection(k Key, pageStep int) {
	total := len(m.Queue.Items)
	if total == 0 {
		return
	}
	idx := clampIndex(m.SelectedIdx, total)
	switch {
	case k.Code == KeyUp || matchRune(k, "kKлЛ"):
		idx = max(0, idx-1)
	case k.Code == KeyDown || matchRune(k, "jJоО"):
		idx = min(total-1, idx+1)
	case k.Code == KeyPageUp:
		idx = max(0, idx-pageStep)
	case k.Code == KeyPageDown:
		idx = min(total-1, idx+pageStep)
	case k.Code == KeyHome || matchRune(k, "gп"):
		idx = 0
	case k.Code == KeyEnd || matchRune(k, "GП"):
		idx = total - 1
	default:
		return
	}
	m.SelectedIdx = idx
	m.SelectedID = m.Queue.Items[idx].ID
}

func (s *State) cycleMergeTrainProject(cur *ViewFrame, m *MergeTrainViewState, delta int) Action {
	ids := make([]string, 0, len(s.Snapshot.Projects)+1)
	ids = append(ids, "")
	for _, p := range s.Snapshot.Projects {
		if p.ID != "" {
			ids = append(ids, p.ID)
		}
	}
	if len(ids) <= 1 {
		return Action{Kind: ActionNone}
	}
	idx := 0
	for i, id := range ids {
		if id == m.ProjectID {
			idx = i
			break
		}
	}
	next := (idx + delta + len(ids)) % len(ids)
	m.ProjectID = ids[next]
	m.ProjectName = kanbanProjectName(s, nil, m.ProjectID)
	m.SelectedID = ""
	m.SelectedIdx = 0
	m.Queue = nil
	m.Detail = nil
	m.LoadedQuery = ""
	m.LoadError = ""
	m.RefreshError = ""
	m.Stale = false
	cur.Scroll = 0
	m.Loading = true
	m.ActiveQuery = m.queryKey()
	return m.fetchAction()
}

// GetMergeTrainQueue performs a strictly read-only GET /v1/merge-train request.
func (c *Client) GetMergeTrainQueue(ctx context.Context, projectID, targetBranch string) (domain.MergeTrainQueueView, error) {
	var view domain.MergeTrainQueueView
	if projectID != "" && !isCanonicalUUID(projectID) {
		return view, fmt.Errorf("%w: invalid project id", ErrUnavailable)
	}
	v := url.Values{}
	if projectID != "" {
		v.Set("project_id", projectID)
	}
	if targetBranch != "" {
		v.Set("target_branch", targetBranch)
	}
	path := "/v1/merge-train"
	if encoded := v.Encode(); encoded != "" {
		path += "?" + encoded
	}
	if err := c.getJSON(ctx, path, &view); err != nil {
		return domain.MergeTrainQueueView{}, err
	}
	return view, nil
}

// GetMergeTrainItem performs a strictly read-only GET /acp/v1/merge-train/items/{item} request.
func (c *Client) GetMergeTrainItem(ctx context.Context, itemID string) (domain.MergeTrainItemDetail, error) {
	var detail domain.MergeTrainItemDetail
	if !isCanonicalUUID(itemID) {
		return detail, fmt.Errorf("%w: invalid merge train item id", ErrUnavailable)
	}
	if err := c.getJSON(ctx, "/acp/v1/merge-train/items/"+itemID, &detail); err != nil {
		return domain.MergeTrainItemDetail{}, err
	}
	return detail, nil
}

func (r *runner) launchMergeTrainFetch(detCtx context.Context, seq uint64, next pendingDetailAction) {
	act := next.action
	if act.MergeTrainParams == nil {
		return
	}
	params := *act.MergeTrainParams
	qKey := mergeTrainParamsKey(params)
	go func() {
		upd := &MergeTrainUpdate{
			QueryKey:  qKey,
			Mode:      params.Mode,
			FetchedAt: time.Now(),
		}
		if params.Mode == MergeTrainModeItem {
			det, err := r.client.GetMergeTrainItem(detCtx, params.ItemID)
			if err != nil {
				upd.Err = err
			} else {
				upd.Detail = &det
			}
		} else {
			q, err := r.client.GetMergeTrainQueue(detCtx, params.ProjectID, params.TargetBranch)
			if err != nil {
				upd.Err = err
			} else {
				upd.Queue = &q
			}
		}
		select {
		case r.detailCh <- detailResult{seq: seq, mergeTrain: upd}:
		case <-detCtx.Done():
		}
	}()
}

func (r *runner) refreshOpenMergeTrain(cur *ViewFrame, manual bool) {
	m := cur.MergeTrain
	if m == nil {
		return
	}
	if !manual && r.state.Status != StatusFresh {
		return
	}
	m.Loading = true
	m.ActiveQuery = m.queryKey()
	r.startDetailFetch(pendingDetailAction{action: m.fetchAction(), force: manual})
}
