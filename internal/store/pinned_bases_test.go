package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func insertMergeTrainFixturesForPinTest(t *testing.T, s *Store, projID, depReqID, revP1, revP2 string) {
	t.Helper()
	p1ID := uuid.NewV4().String()
	p2ID := uuid.NewV4().String()
	depID := uuid.NewV4().String()
	now := "2026-12-28T14:00:00Z"
	insertMT := `INSERT INTO merge_train_items(
 id,project_id,repo_queue_key,target_branch,delivery_branch,initial_request_id,current_request_id,
 state,depends_on_json,merged_revision,enqueued_at,created_at,updated_at
) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`
	rows := []struct {
		id, reqID, state, deps, merged string
	}{
		{p1ID, uuid.NewV4().String(), string(domain.MergeTrainStateMerged), "[]", revP1},
		{p2ID, uuid.NewV4().String(), string(domain.MergeTrainStateMerged), "[]", revP2},
		{depID, depReqID, string(domain.MergeTrainStateQueued), `["` + p1ID + `","` + p2ID + `"]`, ""},
	}
	for _, row := range rows {
		if row.reqID != depReqID {
			r := domain.Request{ID: row.reqID, ProjectID: projID, Goal: "pred", State: "done", Coordinator: domain.Coordinator, CreatedAt: now}
			raw, _ := json.Marshal(r)
			if _, err := s.db.ExecContext(t.Context(), "INSERT INTO work_requests(id,project_id,record) VALUES(?,?,?)", row.reqID, projID, string(raw)); err != nil {
				t.Fatalf("insert pred request: %v", err)
			}
		}
		if _, err := s.db.ExecContext(t.Context(), insertMT, row.id, projID, "repo-key", "main", "artel/mr/"+row.id, row.reqID, row.reqID, row.state, row.deps, row.merged, now, now, now); err != nil {
			t.Fatalf("insert merge_train_items %s: %v", row.id, err)
		}
	}
}

func TestPinnedBaseV42ToV43MigrationAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "artel.sqlite")
	s, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), "DROP TABLE request_profile_overrides; DROP TABLE candidate_commit_intents; DROP TABLE project_smoke_runs; DROP TABLE request_pinned_bases; PRAGMA user_version=42;"); err != nil {
		t.Fatalf("downgrade to v42 fixture: %v", err)
	}
	_ = s.Close()

	s, err = Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("upgrade v42->v43 failed: %v", err)
	}
	defer func() { _ = s.Close() }()
	var ver int
	if err := s.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("user_version=%d want %d err=%v", ver, schemaVersion, err)
	}

	proj := mustCreateProject(t, s, "pin-precedence")
	revA := "1111111111111111111111111111111111111111"
	revP1 := "2222222222222222222222222222222222222222"
	revP2 := "3333333333333333333333333333333333333333"
	commonDir := filepath.Join(proj.RootPath, ".git")

	res, err := s.MutateRequestVerified(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:    proj.ID,
		Goal:         "ordinary pinned request",
		ExpectedHead: revA,
	}, &RequestCommitGuard{
		VerifiedCreateBase: &VerifiedCreateBase{
			ProjectID:     proj.ID,
			ProjectRoot:   proj.RootPath,
			BaseRevision:  revA,
			RepoCommonDir: commonDir,
		},
	})
	if err != nil {
		t.Fatalf("create with pinned base: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(res.Body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if req.PinnedBaseRevision != revA {
		t.Fatalf("pinned_base_revision=%q want %q", req.PinnedBaseRevision, revA)
	}

	gotRev, gotCommon, pinned, err := s.RequestPinnedBase(t.Context(), req.ID)
	if err != nil || !pinned || gotRev != revA || gotCommon != commonDir {
		t.Fatalf("RequestPinnedBase ordinary=(%q,%q,%v,%v), want (%q,%q,true,nil)", gotRev, gotCommon, pinned, err, revA, commonDir)
	}

	insertMergeTrainFixturesForPinTest(t, s, proj.ID, req.ID, revP1, revP2)

	gotRev, gotCommon, pinned, err = s.RequestPinnedBase(t.Context(), req.ID)
	if err != nil || pinned || gotRev != "" || gotCommon != "" {
		t.Fatalf("expected pinned=false with 2 merge-train predecessors, got (%q,%q,%v,%v)", gotRev, gotCommon, pinned, err)
	}
	preds, targetBranch, err := s.RequestMergeTrainPredecessors(t.Context(), req.ID)
	if err != nil || targetBranch != "main" || len(preds) != 2 {
		t.Fatalf("RequestMergeTrainPredecessors=(%v,%q,%v), want 2 preds on main", preds, targetBranch, err)
	}
}
