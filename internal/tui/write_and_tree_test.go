package tui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

func newTestTUIClient(t *testing.T, srvURL string, writeEnabled bool) *Client {
	t.Helper()
	c, err := NewClientWithOptions(localtest.Daemon(t, srvURL), "test-owner-token", writeEnabled)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestTUIReadOnlyModeZeroPOSTs(t *testing.T) {
	var postCount atomic.Int64
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			postCount.Add(1)
		}
		http.Error(w, "unexpected", http.StatusInternalServerError)
	}))

	c := newTestTUIClient(t, srv.URL, false)
	reqID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	key := uuid.NewV4().String()

	if _, err := c.AnswerDecision(t.Context(), reqID, decID, key, "opt-1"); !errors.Is(err, ErrWriteModeDisabled) {
		t.Fatalf("AnswerDecision in read-only mode: got %v, want ErrWriteModeDisabled", err)
	}
	if _, err := c.DecideRequestPlan(t.Context(), reqID, key, 1, domain.PlanDecisionApprove, "", domain.PlanApprovalAwaitingApproval, ""); !errors.Is(err, ErrWriteModeDisabled) {
		t.Fatalf("DecideRequestPlan in read-only mode: got %v, want ErrWriteModeDisabled", err)
	}
	if _, err := c.RetryRequestResearch(t.Context(), reqID, key, 0, uuid.NewV4().String(), ""); !errors.Is(err, ErrWriteModeDisabled) {
		t.Fatalf("RetryRequestResearch in read-only mode: got %v, want ErrWriteModeDisabled", err)
	}
	if postCount.Load() != 0 {
		t.Fatalf("read-only mode issued %d POST requests, want 0", postCount.Load())
	}

	// UI state machine with WriteEnabled=false must never open ViewConfirmWrite on 'a'.
	s := NewState(srv.URL)
	s.Status = StatusFresh
	s.HasSnapshot = true
	s.Snapshot = OverviewSnapshot{
		Attention: []AttentionItem{{
			Key:             "q:" + reqID + ":" + decID,
			Kind:            AttentionQuestion,
			ProjectName:     "Alpha",
			RequestID:       reqID,
			RequestGoal:     "Ship feature",
			DecisionID:      decID,
			QuestionPreview: "Choose option?",
		}},
	}
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'i'}, 30)
	if s.CurrentView().Kind != ViewInbox {
		t.Fatalf("expected ViewInbox on 'i', got %s", s.CurrentView().Kind)
	}
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'a'}, 30)
	if act.Kind != ActionNone || s.CurrentView().Kind != ViewInbox {
		t.Fatalf("read-only 'a' must not open write modal, got act=%+v view=%s", act, s.CurrentView().Kind)
	}
}

func TestKanbanTwoLevelRequestTreeAndSharedFilesRendering(t *testing.T) {
	req1 := uuid.NewV4().String()
	req2 := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	c1 := uuid.NewV4().String()
	c2 := uuid.NewV4().String()

	s := NewState("http://127.0.0.1:7331")
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	now := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey:  s.CurrentView().KanbanTasks.queryKey(s.KanbanTasksLimit),
		FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: []store.KanbanProject{{ID: projID, Name: "Alpha"}},
			Tasks: []store.KanbanTaskItem{
				{
					ID: "card:" + c1, Kind: "card", ProjectID: projID, ProjectName: "Alpha",
					RequestID: req1, RequestGoal: "Auth refactor", RequestState: "in_progress",
					CardID: &c1, Title: "Token guard", BoardStage: "development", StageDetail: "development",
					ResponsibleRole: "developer", ResponsibleActor: "dev-1",
				},
				{
					ID: "card:" + c2, Kind: "card", ProjectID: projID, ProjectName: "Alpha",
					RequestID: req1, RequestGoal: "Auth refactor", RequestState: "in_progress",
					CardID: &c2, Title: "Audit tests", BoardStage: "review", StageDetail: "review",
					CardReviewStatus: "rework_requested", CardReviewRound: 2,
				},
				{
					ID: "req:" + req2, Kind: "request", ProjectID: projID, ProjectName: "Alpha",
					RequestID: req2, RequestGoal: "Billing export", RequestState: "todo",
					Title: "Billing export", BoardStage: "waiting", StageDetail: "todo",
					PlanApproval: &domain.RequestPlanApproval{
						Required: true, Status: domain.PlanApprovalAwaitingApproval, CurrentProposalVersion: 1,
					},
				},
			},
		},
	})

	// Toggle 'v' into Request -> RequestCard tree view.
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 30)
	kt := s.CurrentView().KanbanTasks
	if !kt.GroupByRequest {
		t.Fatal("expected GroupByRequest=true after 'v'")
	}
	lines := RenderPlainLines(s, 110, 24, now)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Запросы → Карточки") ||
		!strings.Contains(joined, "Auth refactor") ||
		!strings.Contains(joined, "├─ [Разработка] Token guard") ||
		!strings.Contains(joined, "└─ [Ревью] Audit tests") ||
		!strings.Contains(joined, "◆ план v1") {
		t.Fatalf("unexpected two-level kanban tree output:\n%s", joined)
	}

	// Move to top (req1) and collapse with Left -> cards hide.
	_ = s.HandleKey(Key{Code: KeyHome}, 30)
	_ = s.HandleKey(Key{Code: KeyLeft}, 30)
	if !kt.CollapsedRequests[req1] {
		t.Fatalf("expected req1 collapsed, got %+v", kt.CollapsedRequests)
	}
	collapsedOut := strings.Join(RenderPlainLines(s, 110, 24, now), "\n")
	if strings.Contains(collapsedOut, "Token guard") {
		t.Fatalf("collapsed request must hide child cards:\n%s", collapsedOut)
	}
	// Expand with Right -> child cards visible again, toggle 'v' back keeps selection valid.
	_ = s.HandleKey(Key{Code: KeyRight}, 30)
	if kt.CollapsedRequests[req1] {
		t.Fatal("expected req1 expanded after Right")
	}
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'v'}, 30)
	if kt.GroupByRequest {
		t.Fatal("expected flat columns after second 'v'")
	}

	// Shared files rendering inside ViewRequest.
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID:      req1,
			ProjectName:    "Alpha",
			Loaded:         true,
			Request:        &domain.Request{ID: req1, ProjectID: projID, Goal: "Auth refactor", State: "in_progress"},
			FilesFetchedAt: now,
			Files: &RequestFilesSnapshot{
				ObservedAt: now.Format(time.RFC3339Nano),
				ProjectID:  projID,
				RequestID:  req1,
				Available:  true,
				Files:      []string{"internal/auth/guard.go"},
				SharedFiles: []RequestSharedFilesPeer{{
					RequestID:   req2,
					ProjectID:   projID,
					ProjectName: "Alpha",
					RequestGoal: "Billing export",
					ObservedAt:  now.Format(time.RFC3339Nano),
					Files:       []string{"internal/auth/guard.go"},
				}},
			},
		},
	})
	reqOut := strings.Join(RenderPlainLines(s, 110, 40, now), "\n")
	if !strings.Contains(reqOut, "Общие файлы с другими активными запросами") ||
		!strings.Contains(reqOut, ShortID(req2)) ||
		!strings.Contains(reqOut, "Billing export") ||
		!strings.Contains(reqOut, "internal/auth/guard.go") ||
		!strings.Contains(reqOut, "справочный характер") {
		t.Fatalf("missing shared files section in ViewRequest:\n%s", reqOut)
	}
}

func TestWriteModalFreezesTargetAcrossLiveRefreshAndDisappearingNeighbor(t *testing.T) {
	req1 := uuid.NewV4().String()
	req2 := uuid.NewV4().String()
	dec1 := uuid.NewV4().String()
	dec2 := uuid.NewV4().String()
	projID := uuid.NewV4().String()

	var answeredPath string
	var answeredBody map[string]any
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/answer"):
			answeredPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&answeredBody)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(domain.RequestDecision{
				ID: dec1, RequestID: req1, Question: "Pick API mode?", Options: []string{"opt-A", "opt-B"}, Choice: "opt-B",
			})
		default:
			http.NotFound(w, r)
		}
	}))

	s := NewState(srv.URL)
	s.WriteEnabled = true
	s.Status = StatusFresh
	s.HasSnapshot = true
	d1 := domain.RequestDecision{
		ID: dec1, RequestID: req1, Question: "Pick API mode?", Options: []string{"opt-A", "opt-B"}, Recommendation: "opt-A",
	}
	d2 := domain.RequestDecision{
		ID: dec2, RequestID: req2, Question: "Neighbor question?", Options: []string{"neighbor-1", "neighbor-2"}, Recommendation: "neighbor-1",
	}
	s.Snapshot = OverviewSnapshot{
		Attention: []AttentionItem{
			{Key: "q:" + req1 + ":" + dec1, Kind: AttentionQuestion, ProjectName: "Alpha", RequestID: req1, RequestGoal: "Target R1", DecisionID: dec1, Decision: &d1},
			{Key: "q:" + req2 + ":" + dec2, Kind: AttentionQuestion, ProjectName: "Alpha", RequestID: req2, RequestGoal: "Neighbor R2", DecisionID: dec2, Decision: &d2},
		},
	}

	_ = s.openKanbanTasks("")
	now := time.Now().UTC()
	qKey := s.CurrentView().KanbanTasks.queryKey(s.KanbanTasksLimit)
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: qKey, FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: []store.KanbanProject{{ID: projID, Name: "Alpha"}},
			Tasks: []store.KanbanTaskItem{
				{ID: "req:" + req1, Kind: "request", ProjectID: projID, ProjectName: "Alpha", RequestID: req1, RequestGoal: "Target R1", BoardStage: "development", OpenQuestions: 1},
				{ID: "req:" + req2, Kind: "request", ProjectID: projID, ProjectName: "Alpha", RequestID: req2, RequestGoal: "Neighbor R2", BoardStage: "development", OpenQuestions: 1},
			},
		},
	})

	// Press 'a' on R1 -> opens ViewConfirmWrite frozen to R1/dec1 and loads authoritative options.
	loadAct := s.HandleKey(Key{Code: KeyRune, Rune: 'a'}, 30)
	if loadAct.Kind != ActionLoadWriteTarget || s.CurrentView().Kind != ViewConfirmWrite {
		t.Fatalf("expected ActionLoadWriteTarget + ViewConfirmWrite, got act=%+v view=%s", loadAct, s.CurrentView().Kind)
	}
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: loadAct.WriteOpSeq, LoadGen: loadAct.WriteLoadGen, Decision: &d1})
	// Select option 2 ("opt-B") and move to confirmation step.
	_ = s.HandleKey(Key{Code: KeyRune, Rune: '2'}, 30)
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	if s.CurrentView().WriteModal.Stage != WriteStageConfirm {
		t.Fatalf("expected WriteStageConfirm, got %s", s.CurrentView().WriteModal.Stage)
	}

	// Simulate live refresh where R1 disappears and kanban selection jumps to neighbor R2!
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: qKey, FetchedAt: now.Add(time.Second),
		Report: store.KanbanTasksReport{
			AsOf:     now.Add(time.Second).Format(time.RFC3339Nano),
			Projects: []store.KanbanProject{{ID: projID, Name: "Alpha"}},
			Tasks: []store.KanbanTaskItem{
				{ID: "req:" + req2, Kind: "request", ProjectID: projID, ProjectName: "Alpha", RequestID: req2, RequestGoal: "Neighbor R2", BoardStage: "development", OpenQuestions: 1},
			},
		},
	})
	s.ApplySnapshot(OverviewSnapshot{
		Attention: []AttentionItem{
			{Key: "q:" + req2 + ":" + dec2, Kind: AttentionQuestion, ProjectName: "Alpha", RequestID: req2, RequestGoal: "Neighbor R2", DecisionID: dec2, Decision: &d2},
		},
	}, nil)

	// Confirm submission: must still target R1/dec1 ("opt-B"), NEVER neighbor R2!
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	if act.Kind != ActionSubmitWrite {
		t.Fatalf("expected ActionSubmitWrite, got %+v", act)
	}
	m := s.CurrentView().WriteModal
	client := newTestTUIClient(t, srv.URL, true)
	if _, err := client.AnswerDecision(t.Context(), m.RequestID, m.DecisionID, m.IdempotencyKey, m.FrozenChoice); err != nil {
		t.Fatalf("AnswerDecision failed: %v", err)
	}
	wantPath := "/acp/v1/requests/" + req1 + "/decisions/" + dec1 + "/answer"
	if answeredPath != wantPath {
		t.Fatalf("wrote to wrong path: got %q want %q", answeredPath, wantPath)
	}
	if answeredBody["choice"] != "opt-B" || answeredBody["responder_kind"] != "human" {
		t.Fatalf("unexpected answer payload: %+v", answeredBody)
	}
}

func TestWriteModalConflictReloadsAndPreservesDraftWithoutAutoApply(t *testing.T) {
	reqID := uuid.NewV4().String()
	s := NewState("http://127.0.0.1:7331")
	s.WriteEnabled = true
	s.Status = StatusFresh

	paV1 := &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalAwaitingApproval, CurrentProposalVersion: 1}
	act := s.openWriteModalForPlan(reqID, "Alpha", "Plan goal", WriteKindPlanDecision, paV1)
	if act.Kind != ActionLoadWriteTarget {
		t.Fatalf("expected ActionLoadWriteTarget, got %+v", act)
	}
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq:        act.WriteOpSeq,
		PlanApproval: paV1,
		Proposal:     &domain.RequestProposal{RequestID: reqID, Version: 1, BaseRevision: strings.Repeat("a", 40), ProposalText: "Plan v1"},
	})

	// Choose revise (2), type draft note, confirm -> submit -> server returns 409 conflict.
	_ = s.HandleKey(Key{Code: KeyRune, Rune: '2'}, 30)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'e'}, 30)
	for _, r := range "Keep q and r?" {
		_ = s.HandleKey(Key{Code: KeyRune, Rune: r}, 30)
	}
	_ = s.HandleKey(Key{Code: KeyEnter}, 30) // finish note edit
	_ = s.HandleKey(Key{Code: KeyEnter}, 30) // to confirm
	subAct := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	if subAct.Kind != ActionSubmitWrite {
		t.Fatalf("expected ActionSubmitWrite, got %+v", subAct)
	}
	m := s.CurrentView().WriteModal
	if m.Note != "Keep q and r?" || m.FrozenNote != "Keep q and r?" {
		t.Fatalf("note editing mishandled q/r/? keys: note=%q frozen=%q", m.Note, m.FrozenNote)
	}

	// Simulate 409 conflict from server -> must trigger fresh load and preserve draft without auto-applying.
	followup := s.ApplyWriteSubmitResult(WriteSubmitResult{
		OpSeq: m.OpSeq,
		Err:   &WriteHTTPStatusError{StatusCode: http.StatusConflict, Code: "conflict", Message: "proposal version mismatch"},
	})
	if followup.Kind != ActionLoadWriteTarget || m.Stage != WriteStageConflict || !m.ConflictReloadPending {
		t.Fatalf("expected pending conflict reload, got followup=%+v stage=%s pending=%v", followup, m.Stage, m.ConflictReloadPending)
	}
	// Pressing Enter/r while conflict reload is pending MUST NOT resume stale v1 target.
	if actPending := s.HandleKey(Key{Code: KeyEnter}, 30); actPending.Kind != ActionNone || m.Stage != WriteStageConflict {
		t.Fatalf("Enter while reload pending must stay blocked in conflict, got act=%+v stage=%s", actPending, m.Stage)
	}
	// Failed conflict reload: Enter/r retries reload instead of resuming stale v1.
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: m.OpSeq, LoadGen: followup.WriteLoadGen, Err: ErrUnavailable})
	retryLoad := s.HandleKey(Key{Code: KeyEnter}, 30)
	if retryLoad.Kind != ActionLoadWriteTarget || m.Stage != WriteStageConflict || retryLoad.WriteLoadGen <= followup.WriteLoadGen {
		t.Fatalf("failed reload resume must re-trigger load, got %+v stage=%s", retryLoad, m.Stage)
	}
	// Stale LoadGen result is ignored.
	paV2 := &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalAwaitingApproval, CurrentProposalVersion: 2}
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: m.OpSeq, LoadGen: followup.WriteLoadGen, PlanApproval: paV2})
	if m.ConflictReloadSucceeded || m.ExpectedVersion != 1 {
		t.Fatalf("stale LoadGen result must be ignored: succeeded=%v ver=%d", m.ConflictReloadSucceeded, m.ExpectedVersion)
	}
	// Fresh LoadGen succeeds: stays in WriteStageConflict, updates version=2, preserves Note draft.
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq:        m.OpSeq,
		LoadGen:      retryLoad.WriteLoadGen,
		PlanApproval: paV2,
		Proposal:     &domain.RequestProposal{RequestID: reqID, Version: 2, BaseRevision: strings.Repeat("b", 40), ProposalText: "Plan v2"},
	})
	if m.Stage != WriteStageConflict || !m.ConflictReloadSucceeded || m.Note != "Keep q and r?" || m.ExpectedVersion != 2 {
		t.Fatalf("conflict reload must stay in WriteStageConflict, update version=2, and preserve Note draft: stage=%s ok=%v ver=%d note=%q", m.Stage, m.ConflictReloadSucceeded, m.ExpectedVersion, m.Note)
	}
}

func TestWriteModalRevmux01Hardening(t *testing.T) {
	t.Run("reject_requires_nonblank_note_in_both_branches", testWriteModalRejectNoteAndPaste)
	t.Run("collapsed_card_toggle_and_secret_redaction_and_long_options", testWriteModalCollapsedToggleAndRedaction)
	t.Run("incomplete_receipt_and_bracketed_paste_reader_and_no_transport_replay", testWriteModalReceiptAndPasteTransport)
}

func testWriteModalRejectNoteAndPaste(t *testing.T) {
	// 1. research_blocked reject requires nonblank note and locks FrozenBlockID.
	reqID := uuid.NewV4().String()
	s := NewState("http://127.0.0.1:7331")
	s.WriteEnabled = true
	pa := &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalResearchBlocked, CurrentProposalVersion: 0, BlockID: uuid.NewV4().String()}
	act := s.openWriteModalForPlan(reqID, "Alpha", "Blocked", WriteKindResearchRetry, pa)
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: act.WriteOpSeq, LoadGen: act.WriteLoadGen, PlanApproval: pa})
	s.CurrentView().Scroll = 15
	_ = s.HandleKey(Key{Code: KeyRune, Rune: '2'}, 30)
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	m := s.CurrentView().WriteModal
	if m.Stage != WriteStageSelect || m.ErrorMessage == "" || s.CurrentView().Scroll != 0 {
		t.Fatalf("blank blocked-reject note must reset scroll and stay in Select, got stage=%s err=%q scroll=%d", m.Stage, m.ErrorMessage, s.CurrentView().Scroll)
	}
	s.CurrentView().Scroll = 12
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'e'}, 30)
	if s.CurrentView().Scroll != 0 {
		t.Fatalf("entering note edit must reset scroll to 0, got %d", s.CurrentView().Scroll)
	}
	_ = s.HandleKey(Key{Code: KeyPaste, Text: "Reason line 1\n\n\nline 2"}, 30)
	if !m.EditingNote || m.Stage != WriteStageSelect || m.Note != "Reason line 1 line 2" {
		t.Fatalf("bracketed paste must stay in editor and flatten newlines, got editing=%v stage=%s note=%q", m.EditingNote, m.Stage, m.Note)
	}
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	if m.FrozenBlockID != pa.BlockID || m.FrozenStatus != domain.PlanApprovalResearchBlocked {
		t.Fatalf("blocked plan reject must lock FrozenStatus=research_blocked and FrozenBlockID=%q, got status=%q block=%q", pa.BlockID, m.FrozenStatus, m.FrozenBlockID)
	}

	testWriteModalAwaitingRejectStatusFence(t, reqID)
}

func testWriteModalAwaitingRejectStatusFence(t *testing.T, reqID string) {
	// 2. awaiting_approval reject also requires nonblank note, resets scroll,
	// locks FrozenStatus=awaiting_approval, and sends expected_status so a
	// concurrent transition to research_blocked v1 returns HTTP 409 and preserves draft.
	s2 := NewState("http://127.0.0.1:7331")
	s2.WriteEnabled = true
	paAwait := &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalAwaitingApproval, CurrentProposalVersion: 1}
	act2 := s2.openWriteModalForPlan(reqID, "Alpha", "Awaiting", WriteKindPlanDecision, paAwait)
	s2.ApplyWriteLoadResult(WriteLoadResult{OpSeq: act2.WriteOpSeq, LoadGen: act2.WriteLoadGen, PlanApproval: paAwait})
	s2.CurrentView().Scroll = 10
	_ = s2.HandleKey(Key{Code: KeyRune, Rune: '3'}, 30)
	_ = s2.HandleKey(Key{Code: KeyEnter}, 30)
	m2 := s2.CurrentView().WriteModal
	if m2.Stage != WriteStageSelect || m2.ErrorMessage == "" || s2.CurrentView().Scroll != 0 {
		t.Fatalf("blank awaiting_approval reject must reset scroll and stay in Select, got stage=%s err=%q scroll=%d", m2.Stage, m2.ErrorMessage, s2.CurrentView().Scroll)
	}
	_ = s2.HandleKey(Key{Code: KeyRune, Rune: 'e'}, 30)
	_ = s2.HandleKey(Key{Code: KeyPaste, Text: "Do not proceed with v1"}, 30)
	_ = s2.HandleKey(Key{Code: KeyEnter}, 30)
	_ = s2.HandleKey(Key{Code: KeyEnter}, 30)
	_ = s2.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	if m2.FrozenStatus != domain.PlanApprovalAwaitingApproval || m2.FrozenBlockID != "" {
		t.Fatalf("awaiting_approval reject must freeze expected_status=awaiting_approval without block_id, got status=%q block=%q", m2.FrozenStatus, m2.FrozenBlockID)
	}
	var gotBody map[string]any
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"conflict","message":"plan approval status changed; refresh before deciding"}`))
	}))
	c := newTestTUIClient(t, srv.URL, true)
	_, err := c.DecideRequestPlan(t.Context(), m2.RequestID, m2.IdempotencyKey, m2.FrozenVersion, m2.FrozenPlanDecision, m2.FrozenNote, m2.FrozenStatus, m2.FrozenBlockID)
	if gotBody["expected_status"] != domain.PlanApprovalAwaitingApproval {
		t.Fatalf("expected wire expected_status=awaiting_approval, got %+v", gotBody)
	}
	if _, hasBlock := gotBody["expected_block_id"]; hasBlock {
		t.Fatalf("awaiting_approval reject must omit expected_block_id, got %+v", gotBody)
	}
	reloadAct := s2.ApplyWriteSubmitResult(WriteSubmitResult{OpSeq: m2.OpSeq, Err: err})
	if reloadAct.Kind != ActionLoadWriteTarget || m2.Stage != WriteStageConflict || m2.Note != "Do not proceed with v1" {
		t.Fatalf("409 on awaiting->research_blocked transition must enter Conflict, trigger reload, and preserve draft; got act=%+v stage=%s note=%q", reloadAct, m2.Stage, m2.Note)
	}

	// 3. Plan approval gate takes precedence over an open question on the same request.
	decID := uuid.NewV4().String()
	s2.Snapshot = OverviewSnapshot{
		Attention: []AttentionItem{{Key: "q:" + reqID + ":" + decID, Kind: AttentionQuestion, RequestID: reqID, DecisionID: decID}},
	}
	gateAct := s2.openWriteModalForRequest(reqID, "Alpha", "Awaiting", paAwait)
	if gateAct.Kind != ActionLoadWriteTarget || s2.CurrentView().WriteModal.Kind != WriteKindPlanDecision {
		t.Fatalf("plan approval gate must take precedence over open question, got act=%+v kind=%s", gateAct, s2.CurrentView().WriteModal.Kind)
	}
}

func testWriteModalCollapsedToggleAndRedaction(t *testing.T) {
	req1 := uuid.NewV4().String()
	req2 := uuid.NewV4().String()
	c1 := uuid.NewV4().String()
	c2 := uuid.NewV4().String()
	projID := uuid.NewV4().String()
	s := NewState("http://127.0.0.1:7331")
	s.Secret = "SUPER_SECRET_OWNER_TOKEN_XYZ_999"
	s.Status = StatusFresh
	s.HasSnapshot = true
	_ = s.openKanbanTasks("")
	now := time.Now().UTC()
	kt := s.CurrentView().KanbanTasks
	s.ApplyKanbanTasks(KanbanTasksUpdate{
		QueryKey: kt.queryKey(s.KanbanTasksLimit), FetchedAt: now,
		Report: store.KanbanTasksReport{
			AsOf:     now.Format(time.RFC3339Nano),
			Projects: []store.KanbanProject{{ID: projID, Name: "Alpha"}},
			Tasks: []store.KanbanTaskItem{
				{ID: "card:" + c1, Kind: "card", ProjectID: projID, ProjectName: "Alpha", RequestID: req1, RequestGoal: "R1", CardID: &c1, Title: "C1", BoardStage: "development"},
				{ID: "card:" + c2, Kind: "card", ProjectID: projID, ProjectName: "Alpha", RequestID: req2, RequestGoal: "R2", CardID: &c2, Title: "C2", BoardStage: "review"},
			},
		},
	})
	kt.CollapsedRequests = map[string]bool{req2: true}
	kt.TreeLastIdx = 0
	kt.SelectedID = "card:" + c2
	kt.toggleGroupByRequest()
	if kt.TreeSelectedKey != "req:"+req2 {
		t.Fatalf("toggling to tree with collapsed card must select req:%s, got %q", req2, kt.TreeSelectedKey)
	}

	s.Views = append(s.Views, ViewFrame{
		Kind: ViewRequest,
		Request: &RequestDetail{
			RequestID: req1, ProjectName: "Alpha", Loaded: true,
			Request:        &domain.Request{ID: req1, ProjectID: projID, Goal: "R1", State: "in_progress"},
			FilesFetchedAt: now,
			Files: &RequestFilesSnapshot{
				ObservedAt: now.Format(time.RFC3339Nano), ProjectID: projID, RequestID: req1, Available: true,
				Files: []string{"a.go"},
				SharedFiles: []RequestSharedFilesPeer{{
					RequestID: req2, ProjectID: projID, ProjectName: "Alpha",
					RequestGoal: "Goal with " + s.Secret + " inside",
					ObservedAt:  now.Format(time.RFC3339Nano), Files: []string{"a.go"},
				}},
			},
		},
	})
	rendered := strings.Join(RenderPlainLines(s, 36, 40, now), "\n")
	if strings.Contains(rendered, "SUPER_SECRET") || strings.Contains(rendered, "TOKEN_XYZ_999") {
		t.Fatalf("owner secret leaked across wrapped shared-file peer lines:\n%s", rendered)
	}

	s.WriteEnabled = true
	prefix := strings.Repeat("option-prefix-", 7)
	opt1, opt2 := prefix+"TAIL-ALPHA", prefix+"TAIL-BETA"
	dec := &domain.RequestDecision{ID: uuid.NewV4().String(), RequestID: req1, Scope: "production-deploy", Question: "Pick?", Options: []string{opt1, opt2}, Recommendation: opt1}
	loadDec := s.openWriteModalForDecision(req1, "Alpha", "R1", dec.ID)
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: loadDec.WriteOpSeq, LoadGen: loadDec.WriteLoadGen, Decision: dec})
	selOut := strings.Join(RenderPlainLines(s, 60, 30, now), "\n")
	if !strings.Contains(selOut, "TAIL-ALPHA") || !strings.Contains(selOut, "TAIL-BETA") || !strings.Contains(selOut, "production-deploy") {
		t.Fatalf("long options or scope missing in Select:\n%s", selOut)
	}
	_ = s.HandleKey(Key{Code: KeyRune, Rune: '2'}, 30)
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	confOut := strings.Join(RenderPlainLines(s, 60, 30, now), "\n")
	if !strings.Contains(confOut, "TAIL-BETA") || !strings.Contains(confOut, "production-deploy") {
		t.Fatalf("long selected option or scope missing in Confirm:\n%s", confOut)
	}
}

func readKeysWithDelay(delay time.Duration, chunks ...string) []Key {
	pr, pw := io.Pipe()
	go func() {
		for i, ch := range chunks {
			if i > 0 {
				time.Sleep(delay)
			}
			_, _ = pw.Write([]byte(ch))
		}
		_ = pw.Close()
	}()
	var got []Key
	for k := range StartKeyReader(pr) {
		got = append(got, k)
	}
	return got
}

func testPasteTransportFraming(t *testing.T) {
	cases := []struct {
		name   string
		delay  time.Duration
		chunks []string
		want   []Key
	}{
		{
			name:   "fragmented_paused_csi_paste",
			delay:  80 * time.Millisecond,
			chunks: []string{"\x1b[20", "0~hello", "\r\n\n\nworld\x1b[201~"},
			want:   []Key{{Code: KeyPaste, Text: "hello\r\n\n\nworld"}},
		},
		{
			name:   "double_paused_esc_bracket_paste",
			delay:  80 * time.Millisecond,
			chunks: []string{"\x1b", "[", "200~2\r\n\n\n\x1b[201~"},
			want:   []Key{{Code: KeyEsc}, {Code: KeyRune, Rune: '['}, {Code: KeyPaste, Text: "2\r\n\n\n"}},
		},
		{
			name:   "fresh_paste_after_timed_out_esc",
			delay:  80 * time.Millisecond,
			chunks: []string{"\x1b", "\x1b[200~2\r\r\x1b[201~"},
			want:   []Key{{Code: KeyEsc}, {Code: KeyPaste, Text: "2\r\r"}},
		},
		{
			name:   "fresh_paste_immediately_after_csi_prefix",
			delay:  10 * time.Millisecond,
			chunks: []string{"\x1b[", "\x1b[200~2\r\r\x1b[201~"},
			want:   []Key{{Code: KeyPaste, Text: "2\r\r"}},
		},
		{
			name:   "fresh_paste_after_paused_csi_prefix",
			delay:  80 * time.Millisecond,
			chunks: []string{"\x1b[", "\x1b[200~2\r\r\x1b[201~"},
			want:   []Key{{Code: KeyEsc}, {Code: KeyRune, Rune: '['}, {Code: KeyPaste, Text: "2\r\r"}},
		},
		{
			name:   "fresh_paste_after_ss3_prefix",
			delay:  10 * time.Millisecond,
			chunks: []string{"\x1bO", "\x1b[200~2\r\r\x1b[201~"},
			want:   []Key{{Code: KeyPaste, Text: "2\r\r"}},
		},
		{
			name:   "long_paused_csi_paste_opener_over_2s",
			delay:  2100 * time.Millisecond,
			chunks: []string{"\x1b[20", "0~2\r\r\x1b[201~"},
			want:   []Key{{Code: KeyPaste, Text: "2\r\r"}},
		},
	}
	for _, tc := range cases {
		got := readKeysWithDelay(tc.delay, tc.chunks...)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
	testStandaloneBracketPrefixTimeout(t)
}

func testStandaloneBracketPrefixTimeout(t *testing.T) {
	readNext := func(ch <-chan Key, label string) Key {
		select {
		case k, ok := <-ch:
			if !ok {
				t.Fatalf("%s: channel closed unexpectedly", label)
			}
			return k
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("%s: timed out waiting for key (decoder blocked)", label)
			return Key{}
		}
	}

	// Standalone '[' after timed-out Esc with NO follow-up byte must release '['
	// promptly while the pipe remains open.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	ch := StartKeyReader(pr)
	_, _ = pw.Write([]byte("\x1b"))
	if k := readNext(ch, "standalone Esc"); k.Code != KeyEsc {
		t.Fatalf("expected KeyEsc, got %+v", k)
	}
	_, _ = pw.Write([]byte("["))
	if k := readNext(ch, "standalone '[' after Esc"); k != (Key{Code: KeyRune, Rune: '['}) {
		t.Fatalf("expected literal '[' without follow-up byte, got %+v", k)
	}

	// Alt+[ (\x1b[) with no immediate follow-up must release Esc + '[' on timeout
	// so a later letter ('j') is NOT swallowed as an unknown CSI sequence.
	pr2, pw2 := io.Pipe()
	defer func() { _ = pw2.Close() }()
	ch2 := StartKeyReader(pr2)
	_, _ = pw2.Write([]byte("\x1b["))
	if k := readNext(ch2, "Alt+[ Esc"); k.Code != KeyEsc {
		t.Fatalf("expected KeyEsc from timed-out \\x1b[, got %+v", k)
	}
	if k := readNext(ch2, "Alt+[ bracket"); k != (Key{Code: KeyRune, Rune: '['}) {
		t.Fatalf("expected literal '[' from timed-out \\x1b[, got %+v", k)
	}
	_, _ = pw2.Write([]byte("j"))
	if k := readNext(ch2, "letter after Alt+["); k != (Key{Code: KeyRune, Rune: 'j'}) {
		t.Fatalf("expected 'j' after timed-out \\x1b[, got %+v", k)
	}
}

func testWriteModalReceiptAndPasteTransport(t *testing.T) {
	testPasteTransportFraming(t)

	var postCount atomic.Int64
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/acp/v1/receipts/") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if r.Method == http.MethodPost {
			postCount.Add(1)
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "drop", http.StatusBadGateway)
			return
		}
		http.NotFound(w, r)
	}))
	c := newTestTUIClient(t, srv.URL, true)
	if _, err := c.GetMutationReceipt(t.Context(), uuid.NewV4().String()); err == nil {
		t.Fatal("expected error for incomplete {} receipt response")
	}
	_, _ = c.GetMutationReceipt(t.Context(), uuid.NewV4().String())
	_, err := c.AnswerDecision(t.Context(), uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String(), "yes")
	var wErr *WriteHTTPStatusError
	if !errors.As(err, &wErr) || !wErr.IsUncertain() {
		t.Fatalf("expected uncertain error on dropped connection, got %v", err)
	}
	if postCount.Load() != 1 {
		t.Fatalf("HTTP transport replayed dropped POST: got %d calls, want 1", postCount.Load())
	}
}

func TestWriteModalLostResponseReconcilesByReceiptWithoutDuplicate(t *testing.T) {
	t.Run("committed_before_response_lost", testWriteModalLostResponseCommitted)
	t.Run("not_committed_retries_with_exact_same_key", testWriteModalLostResponseNotCommitted)
}

func testWriteModalLostResponseCommitted(t *testing.T) {
	reqID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	var postCalls atomic.Int64
	var seenKey string

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/answer"):
			postCalls.Add(1)
			seenKey = r.Header.Get("Idempotency-Key")
			http.Error(w, "gateway drop", http.StatusBadGateway)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/acp/v1/receipts/"):
			key := strings.TrimPrefix(r.URL.Path, "/acp/v1/receipts/")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(store.MutationReceiptStatus{
				Key: key, Found: key == seenKey, Method: "ACP", Path: "answer", Status: 200,
			})
		default:
			http.NotFound(w, r)
		}
	}))

	client := newTestTUIClient(t, srv.URL, true)
	s := NewState(srv.URL)
	s.WriteEnabled = true
	dec := &domain.RequestDecision{ID: decID, RequestID: reqID, Question: "Ship?", Options: []string{"yes", "no"}, Recommendation: "yes"}
	loadDec := s.openWriteModalForDecision(reqID, "Alpha", "Goal", decID)
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: loadDec.WriteOpSeq, LoadGen: loadDec.WriteLoadGen, Decision: dec})
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	m := s.CurrentView().WriteModal
	origKey := m.IdempotencyKey

	_, err := client.AnswerDecision(context.Background(), m.RequestID, m.DecisionID, m.IdempotencyKey, m.FrozenChoice)
	_ = s.ApplyWriteSubmitResult(WriteSubmitResult{OpSeq: m.OpSeq, Err: err})
	if m.Stage != WriteStageUncertain || m.IdempotencyKey != origKey {
		t.Fatalf("expected WriteStageUncertain preserving key %q, got stage=%s key=%q", origKey, m.Stage, m.IdempotencyKey)
	}
	if out := strings.Join(RenderPlainLines(s, 100, 24, time.Now()), "\n"); !strings.Contains(out, "УТОЧНЯЕМ РЕЗУЛЬТАТ") {
		t.Fatalf("expected uncertain banner, got:\n%s", out)
	}
	checkAct := s.HandleKey(Key{Code: KeyRune, Rune: 'r'}, 30)
	if checkAct.Kind != ActionCheckWriteReceipt {
		t.Fatalf("expected ActionCheckWriteReceipt, got %+v", checkAct)
	}
	receipt, err := client.GetMutationReceipt(t.Context(), m.IdempotencyKey)
	if err != nil {
		t.Fatalf("GetMutationReceipt failed: %v", err)
	}
	doneAct := s.ApplyWriteReceiptResult(WriteReceiptResult{OpSeq: m.OpSeq, Receipt: receipt})
	if doneAct.Kind != ActionRefresh || m.Stage != WriteStageDone {
		t.Fatalf("expected WriteStageDone + refresh after receipt hit, got act=%+v stage=%s", doneAct, m.Stage)
	}
	if postCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 POST, got %d", postCalls.Load())
	}
}

func testWriteModalLostResponseNotCommitted(t *testing.T) {
	reqID := uuid.NewV4().String()
	blockID := uuid.NewV4().String()
	var keys []string

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/research-retry"):
			keys = append(keys, r.Header.Get("Idempotency-Key"))
			if len(keys) == 1 {
				http.Error(w, "drop before commit", http.StatusBadGateway)
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["expected_block_id"] != blockID {
				http.Error(w, `{"code":"conflict","message":"missing expected_block_id"}`, http.StatusConflict)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(domain.Request{ID: reqID, State: "todo"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/acp/v1/receipts/"):
			key := strings.TrimPrefix(r.URL.Path, "/acp/v1/receipts/")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(store.MutationReceiptStatus{Key: key, Found: false})
		default:
			http.NotFound(w, r)
		}
	}))

	client := newTestTUIClient(t, srv.URL, true)
	s := NewState(srv.URL)
	s.WriteEnabled = true
	pa := &domain.RequestPlanApproval{
		Required: true, Status: domain.PlanApprovalResearchBlocked,
		CurrentProposalVersion: 0, BlockReasonCode: "research_profile_missing", BlockID: blockID,
	}
	act := s.openWriteModalForPlan(reqID, "Alpha", "Blocked plan", WriteKindResearchRetry, pa)
	s.ApplyWriteLoadResult(WriteLoadResult{OpSeq: act.WriteOpSeq, PlanApproval: pa})
	_ = s.HandleKey(Key{Code: KeyEnter}, 30)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	m := s.CurrentView().WriteModal
	origKey := m.IdempotencyKey

	_, err1 := client.RetryRequestResearch(t.Context(), m.RequestID, m.IdempotencyKey, m.FrozenVersion, m.FrozenBlockID, m.FrozenNote)
	_ = s.ApplyWriteSubmitResult(WriteSubmitResult{OpSeq: m.OpSeq, Err: err1})
	if m.Stage != WriteStageUncertain {
		t.Fatalf("expected WriteStageUncertain, got %s", m.Stage)
	}
	receipt, err := client.GetMutationReceipt(t.Context(), m.IdempotencyKey)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.ApplyWriteReceiptResult(WriteReceiptResult{OpSeq: m.OpSeq, Receipt: receipt})
	if m.Stage != WriteStageRetryConfirm || m.IdempotencyKey != origKey {
		t.Fatalf("expected WriteStageRetryConfirm preserving key %q, got stage=%s key=%q", origKey, m.Stage, m.IdempotencyKey)
	}
	retryAct := s.HandleKey(Key{Code: KeyRune, Rune: 'y'}, 30)
	if retryAct.Kind != ActionSubmitWrite || m.IdempotencyKey != origKey {
		t.Fatalf("expected ActionSubmitWrite with exact same key %q, got act=%+v key=%q", origKey, retryAct, m.IdempotencyKey)
	}
	_, err2 := client.RetryRequestResearch(t.Context(), m.RequestID, m.IdempotencyKey, m.FrozenVersion, m.FrozenBlockID, m.FrozenNote)
	_ = s.ApplyWriteSubmitResult(WriteSubmitResult{OpSeq: m.OpSeq, Err: err2})
	if m.Stage != WriteStageDone {
		t.Fatalf("expected WriteStageDone after retry, got %s err=%v", m.Stage, err2)
	}
	if len(keys) != 2 || keys[0] != origKey || keys[1] != origKey {
		t.Fatalf("retry must reuse exact same Idempotency-Key %q, got %v", origKey, keys)
	}
}

type writeTestScreen struct {
	mu     sync.Mutex
	frames []string
	notify chan struct{}
}

func (s *writeTestScreen) Size() (int, int) { return 110, 32 }

func (s *writeTestScreen) WriteFrame(frame string) error {
	s.mu.Lock()
	s.frames = append(s.frames, frame)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
	return nil
}

func (s *writeTestScreen) Restore() error { return nil }

func (s *writeTestScreen) waitForText(t *testing.T, substr string) {
	t.Helper()
	deadline := time.After(4 * time.Second)
	for {
		s.mu.Lock()
		last := ""
		if len(s.frames) > 0 {
			last = s.frames[len(s.frames)-1]
		}
		s.mu.Unlock()
		if strings.Contains(last, substr) {
			return
		}
		select {
		case <-s.notify:
		case <-deadline:
			t.Fatalf("timed out waiting for %q; last frame:\n%s", substr, last)
		}
	}
}

func TestTUIRunnerWriteFlowEndToEnd(t *testing.T) {
	projID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)

	var postCalls atomic.Int64
	var mu sync.Mutex
	var committedKey string

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/overview"):
			mu.Lock()
			answered := committedKey != ""
			mu.Unlock()
			qs := []store.OverviewQuestion{}
			if !answered {
				qs = append(qs, store.OverviewQuestion{
					DecisionID: decID, RequestID: reqID, ProjectID: projID,
					RequestGoal: "Runner write goal", Author: "coordinator",
					Question: "Proceed with release?", CreatedAt: now,
				})
			}
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf: now,
				Projects: []store.OverviewProject{{
					ID: projID, Name: "RunnerProj", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 1,
				}},
				OpenQuestions:      qs,
				TotalOpenQuestions: len(qs),
				OpenRequests:       []store.OverviewOpenRequest{},
				QueuedRequests:     []store.OverviewOpenRequest{},
				DoneRequests:       []store.OverviewDoneRequest{},
				Blockers:           []store.OverviewBlocker{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/acp/v1/requests/"+reqID+"/decisions":
			mu.Lock()
			choice := ""
			if committedKey != "" {
				choice = "ship"
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestDecision{{
					ID: decID, RequestID: reqID, Question: "Proceed with release?",
					Options: []string{"ship", "hold"}, Recommendation: "ship", Choice: choice,
				}},
				"next_after": 0,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/acp/v1/requests/"+reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: reqID, ProjectID: projID, Goal: "Runner write goal", State: "in_progress", CreatedAt: now,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/acp/v1/requests/"+reqID+"/decisions/"+decID+"/answer":
			postCalls.Add(1)
			mu.Lock()
			committedKey = r.Header.Get("Idempotency-Key")
			mu.Unlock()
			// Commit succeeded on server, then drop response -> client must reconcile by receipt.
			http.Error(w, "lost response after commit", http.StatusBadGateway)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/acp/v1/receipts/"):
			key := strings.TrimPrefix(r.URL.Path, "/acp/v1/receipts/")
			mu.Lock()
			found := committedKey != "" && key == committedKey
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(store.MutationReceiptStatus{
				Key: key, Found: found, Method: "ACP", Path: "answer", Status: 200,
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/acp/v1/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))

	client := newTestTUIClient(t, srv.URL, true)
	screen := &writeTestScreen{notify: make(chan struct{}, 64)}
	keys := make(chan Key, 16)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval: 5 * time.Second,
			WriteEnabled:    true,
		})
	}()

	screen.waitForText(t, "режим записи (--write)")
	screen.waitForText(t, "RunnerProj")

	keys <- Key{Code: KeyRune, Rune: 'i'}
	screen.waitForText(t, "ВХОДЯЩИЕ (1)")

	keys <- Key{Code: KeyRune, Rune: 'a'}
	screen.waitForText(t, "Выберите вариант")

	keys <- Key{Code: KeyEnter}
	screen.waitForText(t, "ПОДТВЕРЖДЕНИЕ ОТПРАВКИ")

	keys <- Key{Code: KeyRune, Rune: 'y'}
	screen.waitForText(t, "УТОЧНЯЕМ РЕЗУЛЬТАТ")

	keys <- Key{Code: KeyRune, Rune: 'r'}
	screen.waitForText(t, "Подтверждено по квитанции")

	if postCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 POST across lost-response reconciliation, got %d", postCalls.Load())
	}

	keys <- Key{Code: KeyCtrlC}
	if err := <-errCh; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func TestTUIRunnerAttentionSubmitsRawOptionNotRedactedDisplay(t *testing.T) {
	projID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	decID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rawOpt := "use test-owner-token"
	redactedOpt := "use [СКРЫТО]"

	var mu sync.Mutex
	var submittedChoice string
	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/overview"):
			_ = json.NewEncoder(w).Encode(store.OverviewReport{
				AsOf: now,
				Projects: []store.OverviewProject{{
					ID: projID, Name: "AuthProj", ReviewMode: domain.ReviewModeRevmux, HasRequests: true, OpenCount: 1,
				}},
				OpenQuestions: []store.OverviewQuestion{{
					DecisionID: decID, RequestID: reqID, ProjectID: projID,
					RequestGoal: "Secret option check", Author: "coordinator",
					Question: "Which credential?", CreatedAt: now,
				}},
				TotalOpenQuestions: 1,
				OpenRequests:       []store.OverviewOpenRequest{},
				QueuedRequests:     []store.OverviewOpenRequest{},
				DoneRequests:       []store.OverviewDoneRequest{},
				Blockers:           []store.OverviewBlocker{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/acp/v1/requests/"+reqID:
			_ = json.NewEncoder(w).Encode(domain.Request{
				ID: reqID, ProjectID: projID, Goal: "Secret option check", State: "in_progress", CreatedAt: now,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/acp/v1/requests/"+reqID+"/decisions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []domain.RequestDecision{{
					ID: decID, RequestID: reqID, Scope: "auth", Question: "Which credential?",
					Options: []string{rawOpt, redactedOpt}, Recommendation: rawOpt,
				}},
				"next_after": 0,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/acp/v1/requests/"+reqID+"/decisions/"+decID+"/answer":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			if c, ok := body["choice"].(string); ok {
				submittedChoice = c
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(domain.RequestDecision{
				ID: decID, RequestID: reqID, Scope: "auth", Question: "Which credential?",
				Options: []string{rawOpt, redactedOpt}, Choice: rawOpt,
			})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/acp/v1/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))

	client := newTestTUIClient(t, srv.URL, true)
	screen := &writeTestScreen{notify: make(chan struct{}, 64)}
	keys := make(chan Key, 16)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval: 5 * time.Second,
			WriteEnabled:    true,
		})
	}()

	screen.waitForText(t, "AuthProj")
	// Open ViewAttention directly from ViewMain (first selectable row is the open question).
	keys <- Key{Code: KeyEnter}
	screen.waitForText(t, "ВОПРОС ВЛАДЕЛЬЦУ")
	// Press 'a' from ViewAttention -> must reload authoritative raw options, never leak token, submit exact rawOpt.
	keys <- Key{Code: KeyRune, Rune: 'a'}
	screen.waitForText(t, "Выберите вариант")
	keys <- Key{Code: KeyEnter}
	screen.waitForText(t, "ПОДТВЕРЖДЕНИЕ ОТПРАВКИ")
	keys <- Key{Code: KeyRune, Rune: 'y'}
	screen.waitForText(t, "Ответ записан и подтверждён")

	keys <- Key{Code: KeyCtrlC}
	if err := <-errCh; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	mu.Lock()
	gotChoice := submittedChoice
	mu.Unlock()
	if gotChoice != rawOpt {
		t.Fatalf("Attention answer submitted %q, want exact raw option %q", gotChoice, rawOpt)
	}
	screen.mu.Lock()
	for _, frame := range screen.frames {
		if strings.Contains(frame, "test-owner-token") {
			screen.mu.Unlock()
			t.Fatal("owner token leaked in rendered TUI frame")
		}
	}
	screen.mu.Unlock()
}

func TestWriteModalPendingEndScrollAndNoteCursorVisibility(t *testing.T) {
	reqID := uuid.NewV4().String()
	s := NewState("http://127.0.0.1:7331")
	s.WriteEnabled = true
	longProposal := strings.Repeat("Detailed step line.\n", 40)
	pa := &domain.RequestPlanApproval{Required: true, Status: domain.PlanApprovalAwaitingApproval, CurrentProposalVersion: 1}
	act := s.openWriteModalForPlan(reqID, "Alpha", "Long plan", WriteKindPlanDecision, pa)
	s.ApplyWriteLoadResult(WriteLoadResult{
		OpSeq: act.WriteOpSeq, LoadGen: act.WriteLoadGen, PlanApproval: pa, RequestState: "todo",
		Proposal: &domain.RequestProposal{RequestID: reqID, Version: 1, BaseRevision: strings.Repeat("a", 40), ProposalText: longProposal},
	})
	// Pending End before rendering body -> blank reject must clear scrollToEnd and keep error visible.
	_ = s.HandleKey(Key{Code: KeyEnd}, 12)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: '3'}, 12)
	_ = s.HandleKey(Key{Code: KeyEnter}, 12)
	errOut := strings.Join(RenderPlainLines(s, 80, 14, time.Now()), "\n")
	if !strings.Contains(errOut, "требуется комментарий") {
		t.Fatalf("blank reject error hidden after pending End:\n%s", errOut)
	}
	// Enter note edit at tight 80x12 height -> cursor line must stay scrolled into view!
	_ = s.HandleKey(Key{Code: KeyEnd}, 12)
	_ = s.HandleKey(Key{Code: KeyRune, Rune: 'e'}, 12)
	_ = s.HandleKey(Key{Code: KeyPaste, Text: strings.Repeat("word ", 40) + "ENDMARKER"}, 12)
	editOut := strings.Join(RenderPlainLines(s, 80, 12, time.Now()), "\n")
	if !strings.Contains(editOut, "ENDMARKER▌") {
		t.Fatalf("note insertion cursor must remain visible on 80x12 terminal:\n%s", editOut)
	}
}
