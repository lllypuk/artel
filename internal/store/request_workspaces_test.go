package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func seedV11WorkspaceDB(t *testing.T, path string) (projectID, projectRoot, reqID, cardID string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{v1Schema, observerSchema, deliverySchema, questionsSchema, resultsSchema, currentReviewsSchema, requestsSchema, acpSchema} {
		if _, err := db.ExecContext(t.Context(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS acp_request_queue (
 request_id TEXT PRIMARY KEY REFERENCES work_requests(id), project_id TEXT NOT NULL REFERENCES projects(id),
 workspace TEXT NOT NULL, last_turn INTEGER NOT NULL DEFAULT 0, served INTEGER NOT NULL DEFAULT 0
);`+acpTurnsSchema); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"ALTER TABLE work_requests ADD COLUMN started_at TEXT",
		"ALTER TABLE request_cards ADD COLUMN created_at TEXT",
		"ALTER TABLE request_channel ADD COLUMN released_block INTEGER NOT NULL DEFAULT 0 CHECK(released_block IN (0,1))",
		metricsSchema,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{db: db}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO metadata(id,instance_id) VALUES(1,?)", uuid.NewV4().String()); err != nil {
		t.Fatal(err)
	}
	projectRoot = t.TempDir()
	p, _ := seedAt(t, s, projectRoot)
	old := workBoard{t, s, p.ID}
	reqID = old.legacyAction("", "owner", "", "create", RequestInput{ProjectID: p.ID, Goal: "v11 open request", ProtocolVersion: domain.RequestProtocolReviewFlow})
	old.legacyAction(reqID, "coordinator", "", "start", RequestInput{})
	cardID = old.legacyAction(reqID, "coordinator", "", "add-card", RequestInput{Title: "v11 card"})
	old.sql("INSERT INTO acp_request_queue(request_id,project_id,workspace) VALUES(?,?,?)", reqID, p.ID, projectRoot)
	claimID := uuid.NewV4().String()
	old.sql(`INSERT INTO acp_turns(claim_id,project_id,request_id,participant,role,card_id,status,phase,claimed_at,ended_at,outcome)
 VALUES(?,?,?,'coordinator','coordinator',NULL,'closed','running','2026-12-12T00:00:00Z','2026-12-12T00:00:01Z','completed')`, claimID, p.ID, reqID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return p.ID, projectRoot, reqID, cardID
}

func assertFailedV12Rollback(t *testing.T, path string, snapBefore Snapshot) {
	t.Helper()
	original := requestWorkspacesSchema
	requestWorkspacesSchema = original + "\nTHIS IS AN INJECTED WORKSPACE MIGRATION ERROR;"
	s, err := Open(t.Context(), path)
	requestWorkspacesSchema = original
	if err == nil {
		_ = s.Close()
		t.Fatal("broken v12 migration succeeded")
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var ver, tables int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='request_workspaces'").Scan(&tables); err != nil {
		t.Fatal(err)
	}
	snapAfterFail, err := (&Store{db: db}).Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if ver != 11 || tables != 0 || !reflect.DeepEqual(snapBefore, snapAfterFail) {
		t.Fatalf("partial v12 migration committed: ver=%d tables=%d", ver, tables)
	}
}

func testWorkspaceIdentity(adminDir string) RequestWorkspaceIdentity {
	return RequestWorkspaceIdentity{
		WorktreeDev: "100",
		WorktreeIno: "2001",
		GitFileDev:  "100",
		GitFileIno:  "2002",
		AdminGitDir: adminDir,
		AdminMarker: uuid.NewV4().String(),
	}
}

func assertUpgradedV12Data(t *testing.T, upgraded *Store, projectRoot, reqID, cardID string) {
	t.Helper()
	var ver int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&ver); err != nil || ver != schemaVersion {
		t.Fatalf("version=%d err=%v", ver, err)
	}
	if _, found, err := upgraded.RequestWorkspace(t.Context(), reqID); err != nil || found {
		t.Fatalf("expected no binding for legacy v11 request, found=%v err=%v", found, err)
	}
	var queueWorkspace string
	if err := upgraded.db.QueryRowContext(t.Context(), "SELECT workspace FROM acp_request_queue WHERE request_id=?", reqID).Scan(&queueWorkspace); err != nil || queueWorkspace != projectRoot {
		t.Fatalf("acp_request_queue.workspace changed: %q %v", queueWorkspace, err)
	}
	turns, err := upgraded.ListACPTurns(t.Context(), ACPTurnFilter{RequestID: reqID})
	if err != nil || len(turns) != 1 {
		t.Fatalf("expected preserved v11 turn, got %+v %v", turns, err)
	}
	cardsRaw, err := upgraded.ReadRequest(t.Context(), RequestTarget{Action: "card", Actor: "owner", RequestID: reqID, CardID: cardID}, RequestQuery{})
	if err != nil || cardsRaw.(domain.RequestCard).ID != cardID {
		t.Fatalf("legacy card unavailable after upgrade: %v", err)
	}
}

func TestRequestWorkspacesV11ToV12MigrationAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v11.sqlite")
	_, projectRoot, reqID, cardID := seedV11WorkspaceDB(t, path)

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	snapBefore, err := (&Store{db: db}).Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	assertFailedV12Rollback(t, path, snapBefore)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	assertUpgradedV12Data(t, upgraded, projectRoot, reqID, cardID)

	wtRoot := filepath.Join(t.TempDir(), "worktrees")
	pinned, created, err := upgraded.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     reqID,
		ProjectRoot:   projectRoot,
		RepoCommonDir: filepath.Join(projectRoot, ".git"),
		BaseRevision:  strings.Repeat("a", 40),
		Branch:        RequestWorkspaceBranchPrefix + reqID,
		WorktreePath:  filepath.Join(wtRoot, reqID),
	})
	if err != nil || !created || pinned.State != RequestWorkspaceBinding {
		t.Fatalf("pin failed after upgrade: created=%v err=%v %+v", created, err, pinned)
	}
	id := testWorkspaceIdentity(filepath.Join(projectRoot, ".git", "worktrees", reqID))
	ready, err := upgraded.MarkRequestWorkspaceReady(t.Context(), reqID, id)
	if err != nil || ready.State != RequestWorkspaceReady || ready.ReadyAt == "" || ready.Identity != id {
		t.Fatalf("mark ready failed: err=%v %+v", err, ready)
	}
	if err := upgraded.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	got, found, err := reopened.RequestWorkspace(t.Context(), reqID)
	if err != nil || !found || got != ready || got.ProjectRoot != projectRoot {
		t.Fatalf("persisted workspace mismatch across reopen: got=%+v want=%+v found=%v err=%v", got, ready, found, err)
	}
}

func TestRequestWorkspacePinImmutabilityReadyAndConstraints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	root := t.TempDir()
	p, _ := seedAt(t, s, root)
	b := workBoard{t, s, p.ID}
	r1, r2 := b.create(), b.create()
	wtBase := filepath.Join(t.TempDir(), "wt")
	base1 := strings.Repeat("1", 40)
	common := filepath.Join(root, ".git")

	in1 := RequestWorkspace{
		RequestID: r1, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1,
		Branch: RequestWorkspaceBranchPrefix + r1, WorktreePath: filepath.Join(wtBase, r1),
	}
	pinned := assertPinOnceAndReadyIdempotent(t, s, in1)
	assertWorkspaceIdentityConstraints(t, s, in1.RequestID, common)
	assertWorkspaceCollisionsAndNotFound(t, s, root, common, wtBase, base1, r2, pinned)
	assertWorkspaceClosedAndArchivedRejections(t, s, b, p.ID, root, common, wtBase, base1, r2)
	assertWorkspaceInvalidInputs(t, s, root, common, wtBase, base1, r2)
}

func assertPinOnceAndReadyIdempotent(t *testing.T, s *Store, in RequestWorkspace) RequestWorkspace {
	t.Helper()
	pinned, created, err := s.PinRequestWorkspace(t.Context(), in)
	if err != nil || !created {
		t.Fatalf("PinRequestWorkspace failed: created=%v err=%v", created, err)
	}
	if pinned.State != RequestWorkspaceBinding || pinned.CreatedAt == "" || pinned.ReadyAt != "" {
		t.Fatalf("unexpected initial binding: %+v", pinned)
	}
	altered := in
	altered.BaseRevision = strings.Repeat("9", 40)
	altered.RepoCommonDir = filepath.Join(t.TempDir(), ".git")
	altered.WorktreePath = filepath.Join(filepath.Dir(in.WorktreePath), "different")
	dup, created, err := s.PinRequestWorkspace(t.Context(), altered)
	if err != nil || created || dup != pinned {
		t.Fatalf("duplicate pin altered or created: created=%v err=%v dup=%+v want=%+v", created, err, dup, pinned)
	}
	id := testWorkspaceIdentity(filepath.Join(in.RepoCommonDir, "worktrees", in.RequestID))
	ready, err := s.MarkRequestWorkspaceReady(t.Context(), in.RequestID, id)
	if err != nil || ready.State != RequestWorkspaceReady || ready.ReadyAt == "" || ready.Identity != id {
		t.Fatalf("MarkRequestWorkspaceReady failed: %v %+v", err, ready)
	}
	readyAgain, err := s.MarkRequestWorkspaceReady(t.Context(), in.RequestID, id)
	if err != nil || readyAgain != ready {
		t.Fatalf("repeat MarkRequestWorkspaceReady altered record: err=%v got=%+v want=%+v", err, readyAgain, ready)
	}
	different := id
	different.WorktreeIno = "9999"
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), in.RequestID, different); !domainErrCode(err, "conflict") {
		t.Fatalf("expected conflict on mismatched ready identity, got %v", err)
	}
	return pinned
}

func assertWorkspaceIdentityConstraints(t *testing.T, s *Store, reqID, common string) {
	t.Helper()
	adminDir := filepath.Join(common, "worktrees", reqID)
	for _, bad := range []RequestWorkspaceIdentity{
		{},
		{WorktreeDev: "abc", WorktreeIno: "1", GitFileDev: "1", GitFileIno: "2", AdminGitDir: adminDir, AdminMarker: uuid.NewV4().String()},
		{WorktreeDev: "1", WorktreeIno: "01", GitFileDev: "1", GitFileIno: "2", AdminGitDir: adminDir, AdminMarker: uuid.NewV4().String()},
		{WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "2", AdminGitDir: "relative", AdminMarker: uuid.NewV4().String()},
		{WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "1", GitFileIno: "2", AdminGitDir: adminDir, AdminMarker: "not-a-uuid"},
	} {
		if _, err := s.MarkRequestWorkspaceReady(t.Context(), reqID, bad); !domainErrCode(err, "invalid_request") {
			t.Fatalf("expected invalid_request for identity %+v, got %v", bad, err)
		}
	}
	if _, err := s.db.ExecContext(t.Context(), `UPDATE request_workspaces SET worktree_dev=NULL WHERE request_id=?`, reqID); err == nil {
		t.Fatal("SQLite CHECK allowed ready row with NULL identity column")
	}
}

func assertWorkspaceCollisionsAndNotFound(t *testing.T, s *Store, root, common, wtBase, base1, r2 string, pinned RequestWorkspace) {
	t.Helper()
	in2Collide := RequestWorkspace{
		RequestID: r2, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1,
		Branch: RequestWorkspaceBranchPrefix + r2, WorktreePath: pinned.WorktreePath,
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), in2Collide); !domainErrCode(err, "conflict") {
		t.Fatalf("expected conflict on colliding worktree_path, got %v", err)
	}
	in2BadRoot := in2Collide
	in2BadRoot.WorktreePath = filepath.Join(wtBase, r2)
	in2BadRoot.ProjectRoot = t.TempDir()
	if _, _, err := s.PinRequestWorkspace(t.Context(), in2BadRoot); !domainErrCode(err, "conflict") {
		t.Fatalf("expected conflict on mismatched project_root, got %v", err)
	}
	unknownID := uuid.NewV4().String()
	inUnknown := RequestWorkspace{
		RequestID: unknownID, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1,
		Branch: RequestWorkspaceBranchPrefix + unknownID, WorktreePath: filepath.Join(wtBase, unknownID),
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), inUnknown); !domainErrCode(err, "not_found") {
		t.Fatalf("expected not_found on unknown request, got %v", err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), unknownID, testWorkspaceIdentity(filepath.Join(common, "worktrees", unknownID))); !domainErrCode(err, "not_found") {
		t.Fatalf("expected not_found on unknown MarkReady, got %v", err)
	}
}

func assertWorkspaceClosedAndArchivedRejections(t *testing.T, s *Store, b workBoard, projectID, root, common, wtBase, base1, r2 string) {
	t.Helper()
	rClosed := b.create()
	b.act(rClosed, "coordinator", "", "start", RequestInput{})
	cClosed := b.act(rClosed, "coordinator", "", "add-card", RequestInput{Title: "done"})
	b.act(rClosed, cClosed, cClosed, "move", RequestInput{State: "development", ExpectedVersion: 1})
	b.act(rClosed, cClosed, cClosed, "move", RequestInput{State: "review", ExpectedVersion: 2, Revision: base1})
	b.act(rClosed, "coordinator", cClosed, "move", RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	b.act(rClosed, "coordinator", "", "close", RequestInput{Revision: base1, Verification: "ok", Summary: "closed"})
	inClosed := RequestWorkspace{
		RequestID: rClosed, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1,
		Branch: RequestWorkspaceBranchPrefix + rClosed, WorktreePath: filepath.Join(wtBase, rClosed),
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), inClosed); !domainErrCode(err, "conflict") {
		t.Fatalf("expected conflict on closed request, got %v", err)
	}
	if _, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String()}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects[0].Archived = true
		snap.Projects[0].Version++
		return Result{Status: 200, Body: []byte(`{}`)}, &Event{Action: "archive", ProjectID: projectID, Timestamp: "2026-12-12T00:00:00Z", Changes: []Change{}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	in2 := RequestWorkspace{
		RequestID: r2, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1,
		Branch: RequestWorkspaceBranchPrefix + r2, WorktreePath: filepath.Join(wtBase, r2),
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), in2); !domainErrCode(err, "conflict") {
		t.Fatalf("expected conflict on archived project, got %v", err)
	}
}

func TestPinRequestWorkspaceRejectsExternalClosure(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "store.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	root := t.TempDir()
	project, _ := seedAt(t, s, root)
	b := workBoard{t, s, project.ID}
	reqID, closure := prepareExternalClosure(t, b)
	if _, err := s.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), closure); err != nil {
		t.Fatal(err)
	}
	in := RequestWorkspace{
		RequestID: reqID, ProjectRoot: root, RepoCommonDir: filepath.Join(root, ".git"),
		BaseRevision: strings.Repeat("1", 40), Branch: RequestWorkspaceBranchPrefix + reqID,
		WorktreePath: filepath.Join(t.TempDir(), reqID),
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), in); !domainErrCode(err, "conflict") {
		t.Fatalf("expected conflict on externally closed request, got %v", err)
	}
}

func assertWorkspaceInvalidInputs(t *testing.T, s *Store, root, common, wtBase, base1, r2 string) {
	t.Helper()
	wtPath := filepath.Join(wtBase, r2)
	for _, bad := range []RequestWorkspace{
		{RequestID: "not-a-uuid", ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1, Branch: RequestWorkspaceBranchPrefix + r2, WorktreePath: wtPath},
		{RequestID: r2, ProjectRoot: "relative", RepoCommonDir: common, BaseRevision: base1, Branch: RequestWorkspaceBranchPrefix + r2, WorktreePath: wtPath},
		{RequestID: r2, ProjectRoot: root, RepoCommonDir: common, BaseRevision: "short", Branch: RequestWorkspaceBranchPrefix + r2, WorktreePath: wtPath},
		{RequestID: r2, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1, Branch: "main", WorktreePath: wtPath},
		{RequestID: r2, ProjectRoot: root, RepoCommonDir: common, BaseRevision: base1, Branch: RequestWorkspaceBranchPrefix + r2, WorktreePath: wtPath, State: RequestWorkspaceReady},
	} {
		if _, _, err := s.PinRequestWorkspace(t.Context(), bad); !domainErrCode(err, "invalid_request") {
			t.Fatalf("expected invalid_request for %+v, got %v", bad, err)
		}
	}
}

func domainErrCode(err error, code string) bool {
	var dErr *domain.Error
	return errors.As(err, &dErr) && dErr.Code == code
}
