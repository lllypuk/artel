package store

import (
	"encoding/json"
	"fmt"
	"path/filepath"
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

// TestOverviewBoundedAndReviewAttribution verifies:
// 1. An open request with a pending/running revmux review (and no active ACP turn)
// is returned even behind >400 completed requests, with done_requests bounded.
// 2. A review-blocked coordinator assignment reports block_source="review" linked
// to the blocking review round even if an older blocked ACP turn existed.
func TestOverviewBoundedAndReviewAttribution(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "overview.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	projID := uuid.NewV4().String()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	projJSON, _ := json.Marshal(domain.Project{
		ID: projID, Name: "ReviewProj", RootPath: t.TempDir(), ReviewMode: domain.ReviewModeRevmux, Version: 1,
	})
	if _, err := st.db.ExecContext(ctx, "INSERT INTO projects(id,root_path,archived,record,review_mode) VALUES(?,?,0,?,?)",
		projID, "/tmp/revproj", string(projJSON), string(domain.ReviewModeRevmux)); err != nil {
		t.Fatal(err)
	}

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
	if len(rep.Projects) != 1 || rep.Projects[0].DoneCount != 420 || rep.Projects[0].OpenCount != 2 {
		t.Fatalf("unexpected project counts: %+v", rep.Projects)
	}
	if len(rep.OpenRequests) != 2 {
		t.Fatalf("expected both open requests past 420 done requests, got %d", len(rep.OpenRequests))
	}

	assertOverviewReviewReport(t, rep, revReqID, revID, blkRevID)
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
