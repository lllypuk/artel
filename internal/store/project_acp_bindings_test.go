package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func assertV33RollbackToV32(t *testing.T, path string) {
	t.Helper()
	original := projectACPBindingsSchema
	projectACPBindingsSchema = original + "\nTHIS IS AN INJECTED V33 MIGRATION ERROR;"
	bad, err := Open(t.Context(), path)
	projectACPBindingsSchema = original
	if err == nil {
		_ = bad.Close()
		t.Fatal("bad v33 migration succeeded")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	var version, tableCount int
	if err := db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name='project_acp_bindings'").Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if version != 32 || tableCount != 0 {
		t.Fatalf("v33 rollback left partial state: version=%d tables=%d", version, tableCount)
	}
}

func TestV32ToV33ProjectACPBindingsMigrationPreservesDataAndReceipts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v32.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	reqID := createStoreRequest(t, s, p.ID, "Existing v32 request")
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	card := mustAddStoreCard(t, s, reqID, "", "Existing v32 card", nil)
	beforeSnap, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents, err := s.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	beforeReceipts := receiptDump(t, s)

	if _, err := s.db.ExecContext(t.Context(), `DROP TABLE project_acp_bindings; PRAGMA user_version=32;`); err != nil {
		t.Fatalf("downgrade to v32: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	assertV33RollbackToV32(t, path)

	upgraded, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("upgrade v32->v33: %v", err)
	}
	defer func() { _ = upgraded.Close() }()
	var version int
	if err := upgraded.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("expected user_version=%d, got %d err=%v", schemaVersion, version, err)
	}
	afterSnap, err := upgraded.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Fatalf("v32->v33 changed snapshot: err=%v", err)
	}
	afterEvents, err := upgraded.Events(t.Context())
	if err != nil || !reflect.DeepEqual(beforeEvents, afterEvents) {
		t.Fatalf("v32->v33 changed events: err=%v", err)
	}
	if string(beforeReceipts) != string(receiptDump(t, upgraded)) {
		t.Fatal("v32->v33 altered mutation receipts")
	}
	if _, err := upgraded.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "card", CardID: card.ID}, RequestQuery{}); err != nil {
		t.Fatalf("v32->v33 lost request card: %v", err)
	}
	bindings, err := upgraded.ListProjectACPBindings(t.Context())
	if err != nil || len(bindings) != 0 {
		t.Fatalf("expected empty bindings after v32 upgrade, got %+v err=%v", bindings, err)
	}
}

func assertProjectBindingColumnsSafe(t *testing.T, s *Store) {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), "SELECT name FROM pragma_table_info('project_acp_bindings')")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var col string
		if err := rows.Scan(&col); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"command", "secret", "token", "home", "binary", "args", "env", "model"} {
			if strings.Contains(col, forbidden) {
				t.Fatalf("project_acp_bindings must not have column %q", col)
			}
		}
	}
}

func TestCreateAndReopenProjectACPBindingPrivacyAndIdempotency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bindings.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	p, _ := seed(t, s)
	assertProjectBindingColumnsSafe(t, s)

	coordVer := strings.Repeat("a", 64)
	devVer := strings.Repeat("b", 64)
	revVer := strings.Repeat("c", 64)
	in := domain.ProjectACPBinding{
		ProjectID:             p.ID,
		CanonicalRoot:         p.RootPath,
		RepoCommonDir:         filepath.Join(p.RootPath, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "codex-coord", Version: coordVer},
		Developer:             domain.ProfileRef{Name: "agy-dev", Version: devVer},
		Review:                &domain.ProfileRef{Name: "revmux-std", Version: revVer},
		MaxConcurrentRequests: 2,
	}

	wrongRoot := in
	wrongRoot.CanonicalRoot = filepath.Join(t.TempDir(), "other")
	if _, err := s.CreateProjectACPBinding(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: "h-bad"}, wrongRoot); err == nil {
		t.Fatal("accepted binding with mismatched canonical root")
	}

	m := Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: "h-ok"}
	res1, err := s.CreateProjectACPBinding(t.Context(), m, in)
	if err != nil || res1.Status != http.StatusCreated {
		t.Fatalf("CreateProjectACPBinding failed: status=%d err=%v", res1.Status, err)
	}
	res2, err := s.CreateProjectACPBinding(t.Context(), m, in)
	if err != nil || res2.Status != res1.Status || string(res2.Body) != string(res1.Body) {
		t.Fatalf("idempotent replay diverged: %+v vs %+v err=%v", res1, res2, err)
	}
	mDiff := m
	mDiff.Hash = "different-hash"
	if _, err := s.CreateProjectACPBinding(t.Context(), mDiff, in); err == nil {
		t.Fatal("accepted idempotency key reuse with different payload hash")
	}
	if _, err := s.CreateProjectACPBinding(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/bind", Hash: "h-2"}, in); err == nil {
		t.Fatal("overwrote existing active project binding")
	}

	s = reopenStore(t, s, path)
	defer func() { _ = s.Close() }()

	got, found, err := s.ProjectACPBinding(t.Context(), p.ID)
	if err != nil || !found {
		t.Fatalf("ProjectACPBinding after reopen: found=%v err=%v", found, err)
	}
	var want domain.ProjectACPBinding
	if err := json.Unmarshal(res1.Body, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened binding mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}

	projects, bindings, err := s.ListProjectsWithACPBindings(t.Context())
	if err != nil || len(projects) != 1 || len(bindings) != 1 || bindings[0].ProjectID != p.ID {
		t.Fatalf("ListProjectsWithACPBindings: projects=%d bindings=%d err=%v", len(projects), len(bindings), err)
	}
}

func assertExistingProjectAttachMatrix(t *testing.T, s *Store, coordRef, devRef, revRef domain.ProfileRef, headSHA string) {
	t.Helper()
	existingProj, _ := seed(t, s)
	baseBinding := domain.ProjectACPBinding{
		CanonicalRoot:         existingProj.RootPath,
		RepoCommonDir:         filepath.Join(existingProj.RootPath, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           coordRef,
		Developer:             devRef,
		MaxConcurrentRequests: 1,
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-missing"}, AttachProjectInput{
		ExistingProjectID: uuid.NewV4().String(), HeadRevision: headSHA, Binding: baseBinding,
	}); err == nil {
		t.Fatal("accepted unknown existing project_id")
	}
	revBinding := baseBinding
	revBinding.Review = &revRef
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-bad-mode"}, AttachProjectInput{
		ExistingProjectID: existingProj.ID, ExpectedReviewMode: domain.ReviewModeRevmux, HeadRevision: headSHA, Binding: revBinding,
	}); err == nil {
		t.Fatal("accepted mismatched review_mode on existing project")
	}

	resExisting, replayedExisting, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-exist-ok"}, AttachProjectInput{
		ExistingProjectID: existingProj.ID, ExpectedReviewMode: domain.ReviewModeCoordinator, HeadRevision: headSHA, Binding: baseBinding,
	})
	if err != nil || replayedExisting || resExisting.Status != http.StatusCreated {
		t.Fatalf("AttachProject existing failed: status=%d replayed=%v err=%v", resExisting.Status, replayedExisting, err)
	}
	var existingReceipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(resExisting.Body, &existingReceipt); err != nil || existingReceipt.CreatedProject || existingReceipt.Project.ID != existingProj.ID {
		t.Fatalf("unexpected existing attach receipt: %+v err=%v", existingReceipt, err)
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-rebind"}, AttachProjectInput{
		ExistingProjectID: existingProj.ID, HeadRevision: headSHA, Binding: baseBinding,
	}); err == nil {
		t.Fatal("allowed rebinding already-bound project")
	}
}

func assertAttachIdempotencyAndDuplicateRoot(t *testing.T, s *Store, mNew Mutation, inNew AttachProjectInput, res1 Result) {
	t.Helper()
	res2, replayed2, err := s.AttachProject(t.Context(), mNew, inNew)
	if err != nil || !replayed2 || res2.Status != res1.Status || string(res2.Body) != string(res1.Body) {
		t.Fatalf("idempotent attach replay diverged: %+v vs %+v replayed=%v err=%v", res1, res2, replayed2, err)
	}
	if got, found, err := s.LookupMutationReceipt(t.Context(), mNew); err != nil || !found || string(got.Body) != string(res1.Body) {
		t.Fatalf("LookupMutationReceipt replay failed: found=%v err=%v", found, err)
	}
	mDiff := mNew
	mDiff.Hash = "different-hash"
	if _, _, err := s.LookupMutationReceipt(t.Context(), mDiff); err == nil {
		t.Fatal("LookupMutationReceipt accepted mismatched payload hash")
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-dup-root"}, inNew); err == nil {
		t.Fatal("accepted duplicate active root attach")
	}
}

func TestAttachProjectAtomicNewExistingConflictsAndIdempotency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "attach.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	coordRef := domain.ProfileRef{Name: "codex-coord", Version: strings.Repeat("a", 64)}
	devRef := domain.ProfileRef{Name: "agy-dev", Version: strings.Repeat("b", 64)}
	revRef := domain.ProfileRef{Name: "revmux-std", Version: strings.Repeat("c", 64)}
	headSHA := strings.Repeat("1", 40)
	rootA := filepath.Join(t.TempDir(), "repo-a")

	inNew := AttachProjectInput{
		Name:         "Repo A",
		Description:  "Attached atomically",
		ReviewMode:   domain.ReviewModeRevmux,
		HeadRevision: headSHA,
		Binding: domain.ProjectACPBinding{
			CanonicalRoot:         rootA,
			RepoCommonDir:         filepath.Join(rootA, ".git"),
			ObjectFormat:          "sha1",
			Coordinator:           coordRef,
			Developer:             devRef,
			Review:                &revRef,
			MaxConcurrentRequests: 2,
		},
	}

	missingRev := inNew
	missingRev.Binding.Review = nil
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-norev"}, missingRev); err == nil {
		t.Fatal("accepted revmux attach without review profile")
	}
	if list, err := s.ListProjects(t.Context()); err != nil || len(list) != 0 {
		t.Fatalf("failed attach leaked project rows: %+v err=%v", list, err)
	}

	mNew := Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-new-a"}
	res1, replayed1, err := s.AttachProject(t.Context(), mNew, inNew)
	if err != nil || replayed1 || res1.Status != http.StatusCreated {
		t.Fatalf("AttachProject new failed: status=%d replayed=%v err=%v", res1.Status, replayed1, err)
	}
	var receipt domain.ProjectAttachmentReceipt
	if err := json.Unmarshal(res1.Body, &receipt); err != nil || !receipt.CreatedProject || receipt.Project.ID == "" || receipt.Binding.ProjectID != receipt.Project.ID || receipt.HeadRevision != headSHA {
		t.Fatalf("unexpected attach receipt: %+v err=%v", receipt, err)
	}
	if events, err := s.Events(t.Context()); err != nil || len(events) != 1 || events[0].Action != "project.create" || events[0].ProjectID != receipt.Project.ID {
		t.Fatalf("expected project.create audit event, got %+v err=%v", events, err)
	}

	assertAttachIdempotencyAndDuplicateRoot(t, s, mNew, inNew, res1)
	assertExistingProjectAttachMatrix(t, s, coordRef, devRef, revRef, headSHA)
}

func seedUniqueAttachProject(t *testing.T, s *Store) domain.Project {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	p := domain.Project{
		ID:           uuid.NewV4().String(),
		Name:         "Attach-" + uuid.NewV4().String()[:8],
		RootPath:     filepath.Join(t.TempDir(), uuid.NewV4().String()),
		ReviewMode:   domain.ReviewModeCoordinator,
		Version:      1,
		QueueVersion: 1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	if _, err := s.Apply(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "fixture", Path: "fixture", Hash: p.ID}, func(snap *Snapshot) (Result, *Event, error) {
		snap.Projects = append(snap.Projects, p)
		snap.Queues[p.ID] = []string{}
		return Result{Status: 201, Body: []byte(`{}`)}, &Event{Action: "project.create", ProjectID: p.ID, Timestamp: now, Changes: []Change{}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertAttachVsCreateRequestRace(t *testing.T, s *Store, makeExistingAttach func(domain.Project) AttachProjectInput) {
	t.Helper()
	for range 8 {
		pRace := seedUniqueAttachProject(t, s)
		start := make(chan struct{})
		var wg sync.WaitGroup
		var attachErr, createErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, attachErr = s.AttachProject(t.Context(), Mutation{
				Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-race-" + pRace.ID,
			}, makeExistingAttach(pRace))
		}()
		go func() {
			defer wg.Done()
			<-start
			_, createErr = s.MutateRequest(t.Context(), RequestTarget{
				Actor: domain.RequestOwner, Action: "create",
			}, uuid.NewV4().String(), RequestInput{
				ProjectID: pRace.ID, Goal: "Concurrent request",
			})
		}()
		close(start)
		wg.Wait()
		if createErr != nil {
			t.Fatalf("concurrent request create failed unexpectedly: %v", createErr)
		}
		if attachErr != nil {
			var domErr *domain.Error
			if !errors.As(attachErr, &domErr) || domErr.Code != "conflict" {
				t.Fatalf("expected conflict on raced attach, got %v", attachErr)
			}
			if _, bound, err := s.ProjectACPBinding(t.Context(), pRace.ID); err != nil || bound {
				t.Fatalf("raced rejected attach left binding behind: bound=%v err=%v", bound, err)
			}
			continue
		}
		if binding, bound, err := s.ProjectACPBinding(t.Context(), pRace.ID); err != nil || !bound || binding.ProjectID != pRace.ID {
			t.Fatalf("committed attach missing binding: bound=%v err=%v", bound, err)
		}
	}
}

func TestAttachProjectForbidsImplicitWakingOfOldQueueAndRace(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "old-queue.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	coordRef := domain.ProfileRef{Name: "codex-coord", Version: strings.Repeat("a", 64)}
	devRef := domain.ProfileRef{Name: "agy-dev", Version: strings.Repeat("b", 64)}
	headSHA := strings.Repeat("2", 40)

	makeExistingAttach := func(p domain.Project) AttachProjectInput {
		return AttachProjectInput{
			ExistingProjectID: p.ID,
			HeadRevision:      headSHA,
			Binding: domain.ProjectACPBinding{
				CanonicalRoot:         p.RootPath,
				RepoCommonDir:         filepath.Join(p.RootPath, ".git"),
				ObjectFormat:          "sha1",
				Coordinator:           coordRef,
				Developer:             devRef,
				MaxConcurrentRequests: 1,
			},
		}
	}

	pOpen := seedUniqueAttachProject(t, s)
	reqOpen := createStoreRequest(t, s, pOpen.ID, "Pre-existing unattached request")
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-open"}, makeExistingAttach(pOpen)); err == nil {
		t.Fatal("attached project with open work request")
	}
	if _, bound, err := s.ProjectACPBinding(t.Context(), pOpen.ID); err != nil || bound {
		t.Fatalf("binding must not exist after rejected attach: bound=%v err=%v", bound, err)
	}

	insertKanbanReview(t, s, reqOpen, "t-old", "run-1", domain.RequestReviewPending, time.Now().UTC())
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?", reqOpen); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET wake=0, phase='idle' WHERE request_id=?", reqOpen); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-rev"}, makeExistingAttach(pOpen)); err == nil {
		t.Fatal("attached project with pending review")
	}

	pBG := seedUniqueAttachProject(t, s)
	goalRes, err := s.RequestEpicGoal(t.Context(), domain.RequestOwner, uuid.NewV4().String(), RequestEpicGoalInput{
		ProjectID: pBG.ID, Brief: "Old queued research", EpicKey: "old-research-key",
	})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(goalRes.Body, &goal); err != nil {
		t.Fatal(err)
	}
	mustEnqueueEpicResearch(t, s, goal.ID, "", sampleResearchInput(pBG.ID, pBG.RootPath, headSHA, 0))
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-bg"}, makeExistingAttach(pBG)); err == nil {
		t.Fatal("attached project with queued background operation")
	}

	pDone := seedUniqueAttachProject(t, s)
	reqDone := createStoreRequest(t, s, pDone.ID, "Already finished request")
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?", reqDone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET wake=1, consumed=1, directed=0, phase='idle' WHERE request_id=?", reqDone); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-done"}, makeExistingAttach(pDone)); err != nil {
		t.Fatalf("expected project with only done requests (wake=1, consumed=1) to attach cleanly, got %v", err)
	}

	assertAttachVsCreateRequestRace(t, s, makeExistingAttach)
}

func TestAttachProjectAllowsFinishedConsumedAssignmentsAndBlocksActivePhases(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "consumed-wake.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	coordRef := domain.ProfileRef{Name: "codex-coord", Version: strings.Repeat("a", 64)}
	devRef := domain.ProfileRef{Name: "agy-dev", Version: strings.Repeat("b", 64)}
	headSHA := strings.Repeat("3", 40)
	makeAttach := func(p domain.Project) AttachProjectInput {
		return AttachProjectInput{
			ExistingProjectID: p.ID,
			HeadRevision:      headSHA,
			Binding: domain.ProjectACPBinding{
				CanonicalRoot:         p.RootPath,
				RepoCommonDir:         filepath.Join(p.RootPath, ".git"),
				ObjectFormat:          "sha1",
				Coordinator:           coordRef,
				Developer:             devRef,
				MaxConcurrentRequests: 1,
			},
		}
	}

	// 1. Finished done + closed_external requests with wake=1, consumed=1 (idle/blocked) must NOT block attach or HasOpenAutonomousWork.
	pFinished := seedUniqueAttachProject(t, s)
	reqDone := createStoreRequest(t, s, pFinished.ID, "Finished done request")
	reqClosedExt := createStoreRequest(t, s, pFinished.ID, "Finished closed_external request")
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?", reqDone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET wake=1, consumed=1, directed=0, phase='idle' WHERE request_id=?", reqDone); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.state','closed_external') WHERE id=?", reqClosedExt); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET wake=1, consumed=1, directed=0, phase='blocked' WHERE request_id=?", reqClosedExt); err != nil {
		t.Fatal(err)
	}
	if hasOpen, err := s.HasOpenAutonomousWork(t.Context(), pFinished.ID); err != nil || hasOpen {
		t.Fatalf("HasOpenAutonomousWork(finished wake=1 consumed=1): hasOpen=%v err=%v", hasOpen, err)
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-finished"}, makeAttach(pFinished)); err != nil {
		t.Fatalf("AttachProject rejected finished done/closed_external project with wake=1 consumed=1: %v", err)
	}

	// 2. Active setup/running phase MUST still block attach even if request state is terminal.
	for _, phase := range []string{"setup", "running"} {
		pActive := seedUniqueAttachProject(t, s)
		reqActive := createStoreRequest(t, s, pActive.ID, "Active phase "+phase)
		if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET record=json_set(record,'$.state','done') WHERE id=?", reqActive); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET wake=1, consumed=1, phase=? WHERE request_id=?", phase, reqActive); err != nil {
			t.Fatal(err)
		}
		if hasOpen, err := s.HasOpenAutonomousWork(t.Context(), pActive.ID); err != nil || !hasOpen {
			t.Fatalf("HasOpenAutonomousWork(phase=%s): expected true, got hasOpen=%v err=%v", phase, hasOpen, err)
		}
		if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-active-" + phase}, makeAttach(pActive)); err == nil {
			t.Fatalf("AttachProject accepted project with active assignment phase=%s", phase)
		}
	}

	// 3. Unfinished request even with wake=1, consumed=1 MUST still block attach.
	pUnfinished := seedUniqueAttachProject(t, s)
	reqOpen := createStoreRequest(t, s, pUnfinished.ID, "Still in progress")
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET wake=1, consumed=1, directed=0, phase='idle' WHERE request_id=?", reqOpen); err != nil {
		t.Fatal(err)
	}
	if hasOpen, err := s.HasOpenAutonomousWork(t.Context(), pUnfinished.ID); err != nil || !hasOpen {
		t.Fatalf("HasOpenAutonomousWork(unfinished): expected true, got hasOpen=%v err=%v", hasOpen, err)
	}
	if _, _, err := s.AttachProject(t.Context(), Mutation{Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-unfin"}, makeAttach(pUnfinished)); err == nil {
		t.Fatal("AttachProject accepted project with unfinished request")
	}
}

func TestBindingRootMismatchRejectsNewWorkAtomically(t *testing.T) {
	ctx := t.Context()
	s := openTest(t)
	root := t.TempDir()
	id := addStoreProject(t, s, root, domain.ReviewModeCoordinator)
	bindStoreTestProject(t, s, id, root, filepath.Join(root, ".git"), 1)
	goalID, proposal := newEpicBrief(t, &reviewStoreBoard{s: s, projectID: id})
	mustReviseEpicGoal(t, s, domain.RequestOwner, goalID, proposal)
	reqKey, decKey := uuid.NewV4().String(), uuid.NewV4().String()
	decide := DecideEpicGoalInput{ProjectID: id, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionApproved}
	create := func() (Result, error) {
		return s.MutateRequest(ctx, RequestTarget{Actor: domain.RequestOwner, Action: "create"}, reqKey, RequestInput{ProjectID: id, Goal: "New request"})
	}
	updateStoreProjectRoot(t, s, id, t.TempDir())
	var issue *domain.Error
	if _, err := create(); !errors.As(err, &issue) || issue.Code != "conflict" {
		t.Errorf("created request on incompatible root: %v", err)
	}
	if _, err := s.DecideEpicGoal(ctx, domain.RequestOwner, goalID, decKey, decide); !errors.As(err, &issue) || issue.Code != "conflict" {
		t.Errorf("approved unserviceable epic: %v", err)
	}
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM work_requests WHERE project_id=?", id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("leaked new work: %d %v", count, err)
	}
	updateStoreProjectRoot(t, s, id, root)
	if _, err := create(); err != nil {
		t.Fatal(err)
	}
	d := mustDecideEpicGoal(t, s, domain.RequestOwner, goalID, decKey, decide)
	if len(d.Requests) != 2 {
		t.Fatalf("expected two requests after root recovery, got %d", len(d.Requests))
	}
}
