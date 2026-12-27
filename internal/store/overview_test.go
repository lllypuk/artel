package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func seedOverviewDoneRequests(t *testing.T, st *Store, projID, now string, count int) {
	t.Helper()
	tx, err := st.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		rid := uuid.NewV4().String()
		rec, _ := json.Marshal(domain.Request{
			ID: rid, ProjectID: projID, Goal: fmt.Sprintf("Old done %d", i), State: "done", Coordinator: domain.Coordinator, CreatedAt: now,
		})
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,1)", rid, projID, string(rec)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func seedOverviewTodoRequests(t *testing.T, st *Store, projID, now string, count int) []string {
	t.Helper()
	tx, err := st.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, count)
	for i := range count {
		rid := uuid.NewV4().String()
		ids = append(ids, rid)
		rec, _ := json.Marshal(domain.Request{
			ID: rid, ProjectID: projID, Goal: fmt.Sprintf("Queued todo %d", i), State: "todo", Coordinator: domain.Coordinator, CreatedAt: now,
		})
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,0)", rid, projID, string(rec)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO acp_assignments(request_id,participant,wake,consumed,phase) VALUES(?, 'coordinator', 1, 0, 'idle')", rid); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func seedOverviewInProgressRequests(t *testing.T, st *Store, projID, now string, count int) []string {
	t.Helper()
	tx, err := st.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, count)
	for i := range count {
		rid := uuid.NewV4().String()
		ids = append(ids, rid)
		rec, _ := json.Marshal(domain.Request{
			ID: rid, ProjectID: projID, Goal: fmt.Sprintf("Idle in_progress %d", i), State: "in_progress", Coordinator: domain.Coordinator, CreatedAt: now,
		})
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,0)", rid, projID, string(rec)); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(t.Context(), "INSERT INTO acp_assignments(request_id,participant,wake,consumed,phase) VALUES(?, 'coordinator', 1, 1, 'idle')", rid); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func seedOverviewRunningACPRequest(t *testing.T, st *Store, projID, now string) string {
	t.Helper()
	reqID := uuid.NewV4().String()
	claimID := uuid.NewV4().String()
	rec, _ := json.Marshal(domain.Request{
		ID: reqID, ProjectID: projID, Goal: "Older running ACP agent", State: "in_progress", Coordinator: domain.Coordinator, CreatedAt: now,
	})
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,0)", reqID, projID, string(rec)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO acp_assignments(request_id,participant,wake,consumed,phase,claim) VALUES(?, 'coordinator', 1, 1, 'running', ?)", reqID, claimID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), `INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,status,phase,claimed_at,adapter,configured_model)
		VALUES(?,?,?,?,?,'open','running',?,'codex','gpt-6.2-astra')`,
		claimID, projID, reqID, domain.Coordinator, domain.Coordinator, now); err != nil {
		t.Fatal(err)
	}
	return reqID
}

func seedOverviewRunningReviewRequest(t *testing.T, st *Store, projID, now string) (reqID, revID string) {
	t.Helper()
	reqID = uuid.NewV4().String()
	revID = uuid.NewV4().String()
	rec, _ := json.Marshal(domain.Request{
		ID: reqID, ProjectID: projID, Goal: "In revmux review", State: "in_progress", Coordinator: domain.Coordinator, ReviewRequired: true, CreatedAt: now,
	})
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,1)", reqID, projID, string(rec)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO acp_assignments(request_id,participant,wake,consumed,phase) VALUES(?, 'coordinator', 0, 0, 'idle')", reqID); err != nil {
		t.Fatal(err)
	}
	rvRec, _ := json.Marshal(domain.RequestReview{
		ID: revID, RequestID: reqID, Round: 1, Cycle: 1, Profile: "hybrid",
		State: domain.RequestReviewRunning, BaseRevision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadRevision: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", CreatedAt: now, StartedAt: now,
	})
	if _, err := st.db.ExecContext(t.Context(), `INSERT INTO request_reviews(id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record)
		VALUES(?,?,1,1,'t1','r1','hybrid','running','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb','[]','ok',?)`,
		revID, reqID, string(rvRec)); err != nil {
		t.Fatal(err)
	}
	return reqID, revID
}

func seedOverviewReviewBlockedRequest(t *testing.T, st *Store, projID string) (reqID, revID string) {
	t.Helper()
	reqID = uuid.NewV4().String()
	revID = uuid.NewV4().String()
	oldTime := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)
	newerTime := time.Now().UTC().Add(-1 * time.Minute).Format(time.RFC3339Nano)
	rec, _ := json.Marshal(domain.Request{
		ID: reqID, ProjectID: projID, Goal: "Review max rounds blocked", State: "in_progress", Coordinator: domain.Coordinator, ReviewRequired: true, CreatedAt: oldTime,
	})
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,1)", reqID, projID, string(rec)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO acp_assignments(request_id,participant,wake,consumed,phase) VALUES(?, 'coordinator', 0, 0, 'blocked')", reqID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(t.Context(), `INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,status,phase,claimed_at,ended_at,outcome,blocked,adapter,configured_model)
		VALUES(?,?,?,?,?,'closed','running',?,?,'stalled',1,'codex','gpt-6.2-astra')`,
		uuid.NewV4().String(), projID, reqID, domain.Coordinator, domain.Coordinator, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	rvRec, _ := json.Marshal(domain.RequestReview{
		ID: revID, RequestID: reqID, Round: 5, Cycle: 1, Profile: "hybrid-final",
		State: domain.RequestReviewFailed, GatingCount: 2, StopReason: "max review rounds reached",
		BaseRevision: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadRevision: "cccccccccccccccccccccccccccccccccccccccc", CreatedAt: newerTime, FinishedAt: newerTime,
	})
	if _, err := st.db.ExecContext(t.Context(), `INSERT INTO request_reviews(id,request_id,round,cycle,revmux_task,revmux_run,profile,state,base_revision,head_revision,cards_json,verification,record)
		VALUES(?,?,5,1,'t2','r5','hybrid-final','failed','aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa','cccccccccccccccccccccccccccccccccccccccc','[]','ok',?)`,
		revID, reqID, string(rvRec)); err != nil {
		t.Fatal(err)
	}
	return reqID, revID
}

func seedOverviewQuestionRequest(t *testing.T, st *Store, projID, now string) (reqID, decID string) {
	t.Helper()
	reqID = uuid.NewV4().String()
	decID = uuid.NewV4().String()
	rec, _ := json.Marshal(domain.Request{
		ID: reqID, ProjectID: projID, Goal: "Older open question", State: "in_progress", Coordinator: domain.Coordinator, CreatedAt: now,
	})
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,0)", reqID, projID, string(rec)); err != nil {
		t.Fatal(err)
	}
	decRec, _ := json.Marshal(domain.RequestDecision{
		ID: decID, RequestID: reqID, Author: domain.Coordinator, Recipient: domain.RequestOwner,
		Question: "Choose option?", Scope: "API", Options: []string{"A", "B"}, Recommendation: "A", CreatedAt: now,
	})
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)", decID, reqID, string(decRec)); err != nil {
		t.Fatal(err)
	}
	return reqID, decID
}

func seedOverviewProject(t *testing.T, st *Store, name string, mode domain.ReviewMode) string {
	t.Helper()
	projID := uuid.NewV4().String()
	projJSON, _ := json.Marshal(domain.Project{
		ID: projID, Name: name, RootPath: t.TempDir(), ReviewMode: mode, Version: 1,
	})
	if _, err := st.db.ExecContext(t.Context(), "INSERT INTO projects(id,root_path,archived,record,review_mode) VALUES(?,?,0,?,?)",
		projID, "/tmp/"+projID, string(projJSON), string(mode)); err != nil {
		t.Fatal(err)
	}
	return projID
}

// TestOverviewBoundedAndReviewAttribution verifies:
// 1. An open request with a pending/running revmux review (and no active ACP turn)
// is returned even behind >400 completed requests, with done_requests bounded.
// 2. A review-blocked coordinator assignment reports block_source="review" linked
// to the blocking review round even if an older blocked ACP turn existed.
// 3. Empty vs non-empty projects are distinguished via indexed has_requests without
// full-history done_count scans.
func TestOverviewBoundedAndReviewAttribution(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	projID := seedOverviewProject(t, st, "ReviewProj", domain.ReviewModeRevmux)
	doneOnlyProj := seedOverviewProject(t, st, "DoneOnlyProj", domain.ReviewModeCoordinator)
	emptyProj := seedOverviewProject(t, st, "EmptyProj", domain.ReviewModeCoordinator)

	// Older done requests in DoneOnlyProj are outside global done_limit=10, yet HasRequests must stay true.
	seedOverviewDoneRequests(t, st, doneOnlyProj, now, 3)
	seedOverviewDoneRequests(t, st, projID, now, 420)
	revReqID, revID := seedOverviewRunningReviewRequest(t, st, projID, now)
	_, blkRevID := seedOverviewReviewBlockedRequest(t, st, projID)

	rep, err := st.Overview(ctx, OverviewQuery{OpenLimit: 50, DoneLimit: 10})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	if !rep.DoneTruncated || len(rep.DoneRequests) != 10 {
		t.Fatalf("expected bounded 10 done requests with done_truncated=true, got len=%d trunc=%v", len(rep.DoneRequests), rep.DoneTruncated)
	}
	projByID := make(map[string]OverviewProject, len(rep.Projects))
	for _, p := range rep.Projects {
		projByID[p.ID] = p
	}
	if p := projByID[projID]; !p.HasRequests || p.OpenCount != 2 {
		t.Fatalf("unexpected ReviewProj summary: %+v", p)
	}
	if p := projByID[doneOnlyProj]; !p.HasRequests || p.OpenCount != 0 {
		t.Fatalf("DoneOnlyProj with older done requests must report HasRequests=true: %+v", p)
	}
	if p := projByID[emptyProj]; p.HasRequests || p.OpenCount != 0 {
		t.Fatalf("EmptyProj must report HasRequests=false: %+v", p)
	}
	if len(rep.OpenRequests) != 2 {
		t.Fatalf("expected both open requests past 420 done requests, got %d", len(rep.OpenRequests))
	}

	assertOverviewReviewReport(t, rep, revReqID, revID, blkRevID)
}

// TestOverviewPrioritizesAttentionAndActiveOverNewerTodos verifies:
// Older open question, blocker, and active review in Project Beta are never crowded
// out by newer queued todo requests in Project Alpha under a small open_limit, and
// cursor pagination via open_after visits all remaining open requests without duplicates.
func TestOverviewPrioritizesAttentionAndActiveOverNewerTodos(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview_prio.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	betaID := seedOverviewProject(t, st, "Beta", domain.ReviewModeRevmux)
	alphaID := seedOverviewProject(t, st, "Alpha", domain.ReviewModeCoordinator)

	// Seed OLDER attention & live-executor items in Beta first (lowest rowids).
	qReqID, decID := seedOverviewQuestionRequest(t, st, betaID, now)
	blkReqID, _ := seedOverviewReviewBlockedRequest(t, st, betaID)
	runReqID := seedOverviewRunningACPRequest(t, st, betaID, now)
	revReqID, _ := seedOverviewRunningReviewRequest(t, st, betaID, now)

	// Seed 10 NEWER idle in_progress requests + 10 NEWER todo requests in Alpha (highest rowids).
	seedOverviewInProgressRequests(t, st, alphaID, now, 10)
	seedOverviewTodoRequests(t, st, alphaID, now, 10)

	// With open_limit=5, all 4 older Beta items (2 Tier-1 attention + 2 Tier-2 live executors)
	// must appear on page 1 ahead of Alpha's 10 newer in_progress requests, while Alpha's
	// 10 newer todo requests are served independently in the reserved queued_requests slice.
	p1, err := st.Overview(ctx, OverviewQuery{OpenLimit: 5, QueueLimit: 4, DoneLimit: 0})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if !p1.OpenTruncated || p1.AttentionTruncated || p1.ActiveTruncated || p1.OpenNextAfter == "" {
		t.Fatalf("expected open_truncated=true attention_truncated=false active_truncated=false with cursor, got trunc=%v attnTrunc=%v activeTrunc=%v cursor=%q",
			p1.OpenTruncated, p1.AttentionTruncated, p1.ActiveTruncated, p1.OpenNextAfter)
	}
	if !p1.QueuedTruncated || len(p1.QueuedRequests) != 4 {
		t.Fatalf("expected reserved queued_requests len=4 with queued_truncated=true, got len=%d trunc=%v", len(p1.QueuedRequests), p1.QueuedTruncated)
	}
	if len(p1.OpenQuestions) != 1 || p1.OpenQuestions[0].DecisionID != decID || p1.TotalOpenQuestions != 1 {
		t.Fatalf("older Beta question crowded out: %+v total=%d", p1.OpenQuestions, p1.TotalOpenQuestions)
	}
	if len(p1.Blockers) != 1 || p1.Blockers[0].RequestID != blkReqID {
		t.Fatalf("older Beta blocker crowded out: %+v", p1.Blockers)
	}
	gotIDs := make(map[string]bool)
	for _, r := range p1.OpenRequests {
		gotIDs[r.ID] = true
	}
	for _, want := range []string{qReqID, blkReqID, runReqID, revReqID} {
		if !gotIDs[want] {
			t.Fatalf("missing prioritized Beta request %s on page 1 (got %v)", want, gotIDs)
		}
	}

	// Paginate through all remaining open_requests (4 Beta + 10 Alpha in_progress = 14 unique).
	assertOverviewPaginationComplete(t, st, p1.OpenNextAfter, gotIDs, 14)
	assertOverviewTier1AndTier2Boundary(t, st, runReqID, revReqID)
}

func seedMaximalOpenQuestions(t *testing.T, st *Store, projID, now string, count int) {
	t.Helper()
	ctx := t.Context()
	bigReqID := uuid.NewV4().String()
	bigReqRec, _ := json.Marshal(domain.Request{
		ID: bigReqID, ProjectID: projID, Goal: strings.Repeat("G", 16000), State: "in_progress", Coordinator: domain.Coordinator, CreatedAt: now,
	})
	if _, err := st.db.ExecContext(ctx, "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,0)", bigReqID, projID, string(bigReqRec)); err != nil {
		t.Fatal(err)
	}
	opts := make([]string, 32)
	for i := range opts {
		opts[i] = fmt.Sprintf("opt-%02d-%s", i, strings.Repeat("O", 1000))
	}
	bigQuestion := strings.Repeat("Q", 4096)
	bigScope := strings.Repeat("S", 4096)
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for range count {
		did := uuid.NewV4().String()
		decRec, _ := json.Marshal(domain.RequestDecision{
			ID: did, RequestID: bigReqID, Author: domain.Coordinator, Recipient: domain.RequestOwner,
			Question: bigQuestion, Scope: bigScope, Options: opts, Recommendation: opts[0], CreatedAt: now,
		})
		if _, err := tx.ExecContext(ctx, "INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)", did, bigReqID, string(decRec)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func assertOverviewQuestionPaginationComplete(t *testing.T, st *Store, p1 OverviewReport, wantTotal int, wantDecID string) {
	t.Helper()
	seenQ := make(map[string]bool, wantTotal)
	for _, q := range p1.OpenQuestions {
		seenQ[q.DecisionID] = true
	}
	cursor := p1.QuestionNextAfter
	for range 10 {
		if cursor == 0 {
			break
		}
		pg, err := st.Overview(t.Context(), OverviewQuery{OpenLimit: 1, OmitQueue: true, DoneLimit: 0, QuestionLimit: 50, QuestionAfter: cursor})
		if err != nil {
			t.Fatalf("question page after=%d: %v", cursor, err)
		}
		for _, q := range pg.OpenQuestions {
			if seenQ[q.DecisionID] {
				t.Fatalf("duplicate question %s across question_after pages", q.DecisionID)
			}
			seenQ[q.DecisionID] = true
		}
		cursor = pg.QuestionNextAfter
	}
	if cursor != 0 || len(seenQ) != wantTotal || !seenQ[wantDecID] {
		t.Fatalf("question pagination incomplete: cursor=%d unique=%d hasWant=%v", cursor, len(seenQ), seenQ[wantDecID])
	}
}

// TestOverviewManyMaximalQuestionsOnOneRequestStayCompactAndPaginate covers adversarial-2:
// 105 maximal ~42 KiB open decisions on one request (>4.4 MiB raw) must never blow up
// GET /v1/overview even with small open_limit, must keep other projects visible, report
// exact open-question counts, and paginate cleanly via question_after.
func TestOverviewManyMaximalQuestionsOnOneRequestStayCompactAndPaginate(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview_many_q.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	alphaID := seedOverviewProject(t, st, "Alpha", domain.ReviewModeCoordinator)
	betaID := seedOverviewProject(t, st, "Beta", domain.ReviewModeCoordinator)

	seedMaximalOpenQuestions(t, st, alphaID, now, 105)
	_, betaDecID := seedOverviewQuestionRequest(t, st, betaID, now)
	betaRunReqID := seedOverviewRunningACPRequest(t, st, betaID, now)

	p1, err := st.Overview(ctx, OverviewQuery{OpenLimit: 1, OmitQueue: true, DoneLimit: 0, QuestionLimit: 50})
	if err != nil {
		t.Fatalf("Overview page 1: %v", err)
	}
	encoded, err := json.Marshal(p1)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > 256*1024 {
		t.Fatalf("compact overview with 50/106 maximal questions should stay tiny (<256 KiB), got %d bytes", len(encoded))
	}
	if p1.TotalOpenQuestions != 106 || !p1.QuestionsTruncated || p1.QuestionNextAfter <= 0 {
		t.Fatalf("expected total=106 truncated=true next_after>0, got total=%d trunc=%v next=%d", p1.TotalOpenQuestions, p1.QuestionsTruncated, p1.QuestionNextAfter)
	}

	assertOverviewQuestionPaginationComplete(t, st, p1, 106, betaDecID)

	full, err := st.Overview(ctx, OverviewQuery{OpenLimit: 10, QueueLimit: 10, DoneLimit: 0, QuestionLimit: 200})
	if err != nil {
		t.Fatal(err)
	}
	fullBytes, _ := json.Marshal(full)
	if len(fullBytes) > 256*1024 {
		t.Fatalf("full 106-question compact overview should stay <256 KiB, got %d bytes", len(fullBytes))
	}
	foundBetaRun := false
	for _, r := range full.OpenRequests {
		if r.ID == betaRunReqID && r.Running != nil {
			foundBetaRun = true
		}
	}
	if !foundBetaRun {
		t.Fatalf("Beta running agent missing when Alpha has 105 maximal open questions")
	}
}

// TestOverviewReservedQueueIndependentOfQuestionsAndInProgress covers adversarial-3:
// even when open_limit is completely filled by open-question requests (or in_progress
// requests), queued_requests returns the reserved slice of todo requests with honest
// queued_truncated rather than hiding the queue behind open_limit.
func TestOverviewReservedQueueIndependentOfQuestionsAndInProgress(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview_queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	projID := seedOverviewProject(t, st, "QueueProj", domain.ReviewModeCoordinator)
	for range 5 {
		seedOverviewQuestionRequest(t, st, projID, now)
	}
	todoIDs := seedOverviewTodoRequests(t, st, projID, now, 1)
	seedOverviewDoneRequests(t, st, projID, now, 1)

	rep, err := st.Overview(ctx, OverviewQuery{OpenLimit: 5, QueueLimit: 10, DoneLimit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.OpenRequests) != 5 || rep.OpenTruncated {
		t.Fatalf("expected 5 question open_requests with open_truncated=false, got len=%d trunc=%v", len(rep.OpenRequests), rep.OpenTruncated)
	}
	if len(rep.QueuedRequests) != 1 || rep.QueuedRequests[0].ID != todoIDs[0] || rep.QueuedTruncated {
		t.Fatalf("expected 1 reserved queued todo request with queued_truncated=false, got %+v trunc=%v", rep.QueuedRequests, rep.QueuedTruncated)
	}

	// Add 10 in_progress and 4 more todo requests: open_limit=5 is saturated, yet queue_limit=3
	// returns 3 todos with queued_truncated=true.
	seedOverviewInProgressRequests(t, st, projID, now, 10)
	seedOverviewTodoRequests(t, st, projID, now, 4)
	rep2, err := st.Overview(ctx, OverviewQuery{OpenLimit: 5, QueueLimit: 3, DoneLimit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !rep2.OpenTruncated || len(rep2.QueuedRequests) != 3 || !rep2.QueuedTruncated {
		t.Fatalf("expected open_truncated=true and 3 queued todos with queued_truncated=true, got openTrunc=%v qLen=%d qTrunc=%v",
			rep2.OpenTruncated, len(rep2.QueuedRequests), rep2.QueuedTruncated)
	}
}

func assertOverviewPaginationComplete(t *testing.T, st *Store, cursor string, gotIDs map[string]bool, wantTotal int) {
	t.Helper()
	for range 10 {
		if cursor == "" {
			break
		}
		pg, err := st.Overview(t.Context(), OverviewQuery{OpenLimit: 5, OmitQueue: true, DoneLimit: 0, OmitQuestions: true, OpenAfter: cursor})
		if err != nil {
			t.Fatalf("page cursor=%s: %v", cursor, err)
		}
		for _, r := range pg.OpenRequests {
			if gotIDs[r.ID] {
				t.Fatalf("duplicate open request %s across overview pages", r.ID)
			}
			gotIDs[r.ID] = true
		}
		cursor = pg.OpenNextAfter
	}
	if cursor != "" || len(gotIDs) != wantTotal {
		t.Fatalf("pagination incomplete: cursor=%q unique=%d want %d", cursor, len(gotIDs), wantTotal)
	}
}

func assertOverviewTier1AndTier2Boundary(t *testing.T, st *Store, runReqID, revReqID string) {
	t.Helper()
	// Exact boundary: 2 Tier-1 attention requests with open_limit=2 must return
	// attention_truncated=false AND active_truncated=true so client fetches Tier 2 live executors!
	b1, err := st.Overview(t.Context(), OverviewQuery{OpenLimit: 2, DoneLimit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if !b1.OpenTruncated || b1.AttentionTruncated || !b1.ActiveTruncated || !strings.HasPrefix(b1.OpenNextAfter, "1:") {
		t.Fatalf("exact tier-1 boundary must signal active_truncated=true: open=%v attn=%v active=%v cursor=%q",
			b1.OpenTruncated, b1.AttentionTruncated, b1.ActiveTruncated, b1.OpenNextAfter)
	}
	b2, err := st.Overview(t.Context(), OverviewQuery{OpenLimit: 2, DoneLimit: 0, OpenAfter: b1.OpenNextAfter})
	if err != nil {
		t.Fatal(err)
	}
	if b2.AttentionTruncated || b2.ActiveTruncated || !b2.OpenTruncated {
		t.Fatalf("page 2 should finish all tier-2 live executors: open=%v attn=%v active=%v",
			b2.OpenTruncated, b2.AttentionTruncated, b2.ActiveTruncated)
	}
	seen := map[string]bool{}
	for _, r := range b2.OpenRequests {
		seen[r.ID] = true
	}
	if !seen[runReqID] || !seen[revReqID] {
		t.Fatalf("expected both live executors (%s, %s) on page 2, got %v", runReqID, revReqID, seen)
	}
}

// TestOverviewQueryPlansUsePartialIndexes verifies that refresh queries do not
// perform full-table scans of historical done rows in work_requests or closed decisions.
func TestOverviewQueryPlansUsePartialIndexes(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview_plan.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	checks := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name: "open_counts_by_project",
			query: `SELECT r.project_id, count(*)
				FROM work_requests r CROSS JOIN projects p ON p.id=r.project_id
				WHERE p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')
				GROUP BY r.project_id`,
			wantIndex: "work_requests_open_project",
		},
		{
			name:      "next_question_page",
			query:     overviewQuestionPageSQL,
			args:      []any{10, 51},
			wantIndex: "request_decisions_open",
		},
		{
			name: "tier1_open_decisions",
			query: `SELECT DISTINCT r.rowid
				FROM request_decisions d JOIN work_requests r ON r.id=d.request_id JOIN projects p ON p.id=r.project_id
				WHERE coalesce(json_extract(d.record,'$.choice'),'')='' AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')`,
			wantIndex: "request_decisions_open",
		},
		{
			name: "tier1_blocked_acp",
			query: `SELECT DISTINCT r.rowid
				FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id JOIN projects p ON p.id=r.project_id
				WHERE a.phase!='idle' AND a.phase='blocked' AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')`,
			wantIndex: "acp_assignments_active_phase",
		},
		{
			name: "tier2_active_acp",
			query: `SELECT DISTINCT r.rowid
				FROM acp_assignments a JOIN work_requests r ON r.id=a.request_id JOIN projects p ON p.id=r.project_id
				WHERE a.phase!='idle' AND a.phase IN ('setup','running') AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')`,
			wantIndex: "acp_assignments_active_phase",
		},
		{
			name: "tier2_active_reviews",
			query: `SELECT DISTINCT r.rowid
				FROM request_reviews rv JOIN work_requests r ON r.id=rv.request_id JOIN projects p ON p.id=r.project_id
				WHERE rv.state IN ('pending','running') AND p.archived=0 AND json_extract(r.record,'$.state') IN ('todo','in_progress')`,
			wantIndex: "request_reviews_active",
		},
		{
			name: "tier2_in_progress",
			query: `SELECT r.rowid
				FROM work_requests r CROSS JOIN projects p ON p.id=r.project_id
				WHERE (json_extract(r.record,'$.state')='in_progress')=1 AND json_extract(r.record,'$.state')='in_progress' AND p.archived=0
				ORDER BY r.rowid DESC`,
			wantIndex: "work_requests_in_progress_row",
		},
		{
			name: "tier3_open_tail",
			query: `SELECT r.rowid
				FROM work_requests r CROSS JOIN projects p ON p.id=r.project_id
				WHERE (json_extract(r.record,'$.state') IN ('todo','in_progress'))=1 AND json_extract(r.record,'$.state') IN ('todo','in_progress') AND json_extract(r.record,'$.state')!='in_progress' AND p.archived=0
				ORDER BY r.rowid DESC`,
			wantIndex: "work_requests_open_row",
		},
		{
			name: "done_tail",
			query: `SELECT r.record
				FROM work_requests r CROSS JOIN projects p ON p.id=r.project_id
				WHERE (json_extract(r.record,'$.state') IN ('done','closed_external','rejected'))=1 AND json_extract(r.record,'$.state') IN ('done','closed_external','rejected') AND p.archived=0
				ORDER BY r.rowid DESC LIMIT 51`,
			wantIndex: "work_requests_done_row",
		},
	}

	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := st.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
					t.Fatal(err)
				}
				details = append(details, detail)
			}
			joined := strings.Join(details, " | ")
			if !strings.Contains(joined, tc.wantIndex) {
				t.Fatalf("expected index %s in plan, got: %s", tc.wantIndex, joined)
			}
		})
	}
}

// TestOverviewQueuedRespectsCardDependenciesAndDirectedException verifies that
// isOverviewQueued aligns with eligibleACP (internal/store/acp.go:332-344):
// a planned card waiting on an unfinished dependency is not queued unless directed=1,
// and becomes queued once its dependency reaches done.
func TestOverviewQueuedRespectsCardDependenciesAndDirectedException(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview_deps.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now().UTC().Format(time.RFC3339Nano)
	projID := seedOverviewProject(t, st, "DepsProj", domain.ReviewModeCoordinator)
	reqID := uuid.NewV4().String()
	card1ID := uuid.NewV4().String()
	card2ID := uuid.NewV4().String()

	reqRec, _ := json.Marshal(domain.Request{
		ID: reqID, ProjectID: projID, Goal: "Dependent cards", State: "in_progress", Coordinator: domain.Coordinator, CreatedAt: now,
	})
	if _, err := st.db.ExecContext(ctx, "INSERT INTO work_requests(id,project_id,record,review_required) VALUES(?,?,?,0)", reqID, projID, string(reqRec)); err != nil {
		t.Fatal(err)
	}
	c1Rec, _ := json.Marshal(domain.RequestCard{ID: card1ID, RequestID: reqID, Title: "Card 1", State: "review", Version: 2})
	c2Rec, _ := json.Marshal(domain.RequestCard{ID: card2ID, RequestID: reqID, Title: "Card 2", State: "planned", DependsOn: []string{card1ID}, Version: 1})
	if _, err := st.db.ExecContext(ctx, "INSERT INTO request_cards(id,request_id,record) VALUES(?,?,?),(?,?,?)",
		card1ID, reqID, string(c1Rec), card2ID, reqID, string(c2Rec)); err != nil {
		t.Fatal(err)
	}
	// Card 2 has wake=1 from add-card, coordinator is caught up (wake=1, consumed=1).
	if _, err := st.db.ExecContext(ctx, `INSERT INTO acp_assignments(request_id,participant,wake,consumed,directed,phase)
		VALUES(?, 'coordinator', 1, 1, 0, 'idle'), (?, ?, 1, 0, 0, 'idle')`, reqID, reqID, card2ID); err != nil {
		t.Fatal(err)
	}

	// 1. Dependency Card 1 is still in review -> Card 2 must NOT be reported as queued.
	rep, err := st.Overview(ctx, OverviewQuery{OpenLimit: 10, DoneLimit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.OpenRequests) != 1 || rep.OpenRequests[0].Queued != nil {
		t.Fatalf("card with unfinished depends_on must not be queued, got %+v", rep.OpenRequests)
	}

	// 2. Directed message to Card 2 bypasses depends_on per eligibleACP -> MUST be queued.
	if _, err := st.db.ExecContext(ctx, "UPDATE acp_assignments SET directed=1 WHERE request_id=? AND participant=?", reqID, card2ID); err != nil {
		t.Fatal(err)
	}
	rep, err = st.Overview(ctx, OverviewQuery{OpenLimit: 10, DoneLimit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OpenRequests[0].Queued == nil || rep.OpenRequests[0].Queued.Participant != card2ID {
		t.Fatalf("directed card should be queued even with unfinished depends_on, got %+v", rep.OpenRequests[0].Queued)
	}

	// 3. Clear directed and finish Card 1 -> Card 2 is now ready_for_slot.
	c1Done, _ := json.Marshal(domain.RequestCard{ID: card1ID, RequestID: reqID, Title: "Card 1", State: "done", Version: 3})
	if _, err := st.db.ExecContext(ctx, "UPDATE acp_assignments SET directed=0 WHERE request_id=? AND participant=?", reqID, card2ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.ExecContext(ctx, "UPDATE request_cards SET record=? WHERE id=?", string(c1Done), card1ID); err != nil {
		t.Fatal(err)
	}
	rep, err = st.Overview(ctx, OverviewQuery{OpenLimit: 10, DoneLimit: 0})
	if err != nil {
		t.Fatal(err)
	}
	if rep.OpenRequests[0].Queued == nil || rep.OpenRequests[0].Queued.Participant != card2ID || rep.OpenRequests[0].Queued.QueueReason != "ready_for_slot" {
		t.Fatalf("card with satisfied depends_on should be ready_for_slot, got %+v", rep.OpenRequests[0].Queued)
	}
	if rep.OpenRequests[0].CardVersionSum != 4 {
		t.Fatal("overview did not include both card versions after transition")
	}
	assertInvalidOverviewDependencies(t, st, card2ID)
}

func assertInvalidOverviewDependencies(t *testing.T, st *Store, card2ID string) {
	t.Helper()
	ctx := t.Context()
	for _, malformed := range []string{`{"dep":"unfinished"}`, `"[]"`} {
		if _, err := st.db.ExecContext(ctx, "UPDATE request_cards SET record=json_set(record,'$.depends_on',json(?)) WHERE id=?", malformed, card2ID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Overview(ctx, OverviewQuery{}); err == nil {
			t.Fatalf("invalid dependencies %s treated as ready", malformed)
		}
	}
}

func TestOverviewInvalidClaimTime(t *testing.T) {
	st, err := Open(t.Context(), filepath.Join(t.TempDir(), "claim.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	p := seedOverviewProject(t, st, "project", domain.ReviewModeCoordinator)
	req := seedOverviewRunningACPRequest(t, st, p, time.Now().UTC().Format(time.RFC3339Nano))
	if _, err := st.db.ExecContext(t.Context(), "UPDATE acp_turns SET claimed_at='invalid' WHERE request_id=?", req); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Overview(t.Context(), OverviewQuery{}); err == nil {
		t.Fatal("invalid claim time hidden in overview")
	}
}

func TestOverviewActivityUsesSnapshotTime(t *testing.T) {
	b := board(t)
	r := b.create()
	a := b.start(r, domain.Coordinator)
	at := time.Now().UTC()
	fact := domain.ACPActivity{Kind: "read", Status: "completed"}
	if ok, err := b.RecordACPActivity(t.Context(), a, fact, at); err != nil || !ok {
		t.Fatalf("record activity: %v %v", ok, err)
	}
	for _, tc := range []struct {
		offset time.Duration
		ageMS  int64
	}{{-time.Second, 0}, {time.Second, 1000}, {3 * time.Second, 3000}} {
		report, err := b.Overview(t.Context(), OverviewQuery{AsOf: at.Add(tc.offset)})
		if err != nil || len(report.OpenRequests) != 1 || report.OpenRequests[0].Running == nil {
			t.Fatalf("missing running assignment: %+v %v", report, err)
		}
		run := report.OpenRequests[0].Running
		want := OverviewActivity{Kind: fact.Kind, Status: fact.Status, ObservedAt: at.Format(time.RFC3339Nano), AgeMS: tc.ageMS}
		if run.ClaimID != a.Claim || run.LastActivity == nil || *run.LastActivity != want {
			t.Fatalf("running claim %q, activity %+v, want claim %q and %+v", run.ClaimID, run.LastActivity, a.Claim, want)
		}
	}
}

func TestOverviewQueueRetryDeadline(t *testing.T) {
	now := time.Now()
	deadline := now.UnixMilli() + 1
	cards := map[string]ovCardInfo{"first": {state: "planned"}, "second": {state: "planned"}}
	assigns := []ovAssignment{
		{participant: "first", phase: "idle", wake: 1, directed: true, setupRetryAfter: &deadline},
		{participant: "second", phase: "idle", wake: 1},
	}
	for _, tc := range []struct {
		n                   int
		at                  time.Time
		participant, reason string
	}{
		{1, now, "first", "setup_retry_backoff"},
		{2, now, "second", "ready_for_slot"},
		{2, time.UnixMilli(deadline), "first", "ready_for_slot"},
	} {
		q := selectOverviewQueued(assigns[:tc.n], domain.Request{State: "in_progress"}, cards, 0, tc.at)
		if q == nil || q.Participant != tc.participant || q.QueueReason != tc.reason {
			t.Fatalf("expected %s %s, got %+v", tc.participant, tc.reason, q)
		}
	}
}

func assertOverviewReviewReport(t *testing.T, rep OverviewReport, revReqID, revID, blkRevID string) {
	t.Helper()
	var foundRevReq bool
	for _, r := range rep.OpenRequests {
		if r.ID == revReqID {
			foundRevReq = true
			if r.ActiveReview == nil || r.ActiveReview.ID != revID || r.ActiveReview.State != domain.RequestReviewRunning {
				t.Fatalf("expected active running review on %s, got %+v", revReqID, r.ActiveReview)
			}
		}
	}
	if !foundRevReq {
		t.Fatalf("missing open request %s with active review", revReqID)
	}
	if len(rep.Blockers) != 1 || rep.Blockers[0].BlockSource != domain.RequestBlockSourceReview || rep.Blockers[0].Review == nil || rep.Blockers[0].Review.ID != blkRevID {
		t.Fatalf("expected review-linked blocker for round 5, got %+v", rep.Blockers)
	}
	if rep.Blockers[0].StopReason == nil || *rep.Blockers[0].StopReason != "max review rounds reached" {
		t.Fatalf("expected review stop_reason on blocker, got %+v", rep.Blockers[0])
	}
}
