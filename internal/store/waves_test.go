package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func sampleWaveVersion(title string, webReady bool, hubGoal string) domain.WaveVersion {
	hubProj := domain.WaveProjectSpec{
		Key:                   "HUB",
		Kind:                  domain.WaveProjectExisting,
		ProjectID:             uuid.NewV4().String(),
		Name:                  "HUB",
		RootPath:              "/tmp/hub",
		RepoCommonDir:         "/tmp/hub/.git",
		ObjectFormat:          "sha1",
		ObservedHead:          strings.Repeat("a", 40),
		ReviewMode:            domain.ReviewModeRevmux,
		ReviewRequired:        true,
		BindingSource:         "durable",
		MaxConcurrentRequests: 2,
		SharedRepoGroupLimit:  2,
		Profiles: domain.WaveProfileSet{
			Coordinator: &domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)},
			Developer:   &domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)},
			Review:      &domain.ProfileRef{Name: "revmux-std", Version: strings.Repeat("3", 64)},
		},
		DeliveryScope: domain.RuntimeDeliveryScopeLocal,
		Status:        domain.WavePreviewReady,
		Blockers:      []domain.WaveBlocker{},
	}
	hubProj.ConditionDigest = domain.ComputeWaveProjectConditionDigest(hubProj)

	webStatus := domain.WavePreviewBlocked
	webBlockers := []domain.WaveBlocker{{Code: "mandatory_review_profile_missing", Message: "revmux profile required"}}
	var webReviewRef *domain.ProfileRef
	webMode := domain.ReviewModeCoordinator
	if webReady {
		webStatus = domain.WavePreviewReady
		webBlockers = []domain.WaveBlocker{}
		webReviewRef = &domain.ProfileRef{Name: "revmux-std", Version: strings.Repeat("3", 64)}
		webMode = domain.ReviewModeRevmux
	}
	webProj := domain.WaveProjectSpec{
		Key:                   "WEB",
		Kind:                  domain.WaveProjectAttachNew,
		Name:                  "WEB",
		RootPath:              "/tmp/web",
		RepoCommonDir:         "/tmp/web/.git",
		ObjectFormat:          "sha1",
		ObservedHead:          strings.Repeat("b", 40),
		ReviewMode:            webMode,
		ReviewRequired:        webReady,
		BindingSource:         "pending_attach",
		MaxConcurrentRequests: 1,
		SharedRepoGroupLimit:  1,
		Profiles: domain.WaveProfileSet{
			Coordinator: &domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)},
			Developer:   &domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)},
			Review:      webReviewRef,
		},
		DeliveryScope: domain.RuntimeDeliveryScopeLocal,
		Status:        webStatus,
		Blockers:      webBlockers,
	}
	webProj.ConditionDigest = domain.ComputeWaveProjectConditionDigest(webProj)

	hubItem := domain.WaveWorkItem{
		Key:                  "HUB-2",
		ProjectKey:           "HUB",
		Goal:                 hubGoal,
		ExpectedBaseRevision: hubProj.ObservedHead,
		ReviewRequired:       true,
		DependsOn:            []string{},
		MergeConditions:      []domain.WaveMergeCondition{},
		Permissions:          domain.WavePermissionSummary{DeliveryScope: domain.RuntimeDeliveryScopeLocal},
		Limits:               domain.WaveLimitSummary{ProjectMaxConcurrent: 2, SharedRepoMaxConcurrent: 2, RepoCommonDir: hubProj.RepoCommonDir},
		Status:               domain.WavePreviewReady,
		Blockers:             []domain.WaveBlocker{},
		ReapprovalState:      domain.WaveReapprovalNew,
	}
	hubItem.ConditionDigest = domain.ComputeWaveItemConditionDigest(hubItem, hubProj.ConditionDigest)

	webItemStatus := domain.WavePreviewBlocked
	webItemBlockers := []domain.WaveBlocker{{Code: "mandatory_review_unavailable", Message: "revmux required"}}
	webReapproval := domain.WaveReapprovalBlocked
	if webReady {
		webItemStatus = domain.WavePreviewReady
		webItemBlockers = []domain.WaveBlocker{}
		webReapproval = domain.WaveReapprovalChanged
	}
	webItem := domain.WaveWorkItem{
		Key:                  "WEB-1",
		ProjectKey:           "WEB",
		Goal:                 "Build WEB-1",
		ExpectedBaseRevision: webProj.ObservedHead,
		ReviewRequired:       true,
		DependsOn:            []string{},
		MergeConditions:      []domain.WaveMergeCondition{},
		Permissions:          domain.WavePermissionSummary{DeliveryScope: domain.RuntimeDeliveryScopeLocal, AllowsProjectAttach: true},
		Limits:               domain.WaveLimitSummary{ProjectMaxConcurrent: 1, SharedRepoMaxConcurrent: 1, RepoCommonDir: webProj.RepoCommonDir},
		Status:               webItemStatus,
		Blockers:             webItemBlockers,
		ReapprovalState:      webReapproval,
	}
	webItem.ConditionDigest = domain.ComputeWaveItemConditionDigest(webItem, webProj.ConditionDigest)

	v := domain.WaveVersion{
		Title:              title,
		Projects:           []domain.WaveProjectSpec{hubProj, webProj},
		Items:              []domain.WaveWorkItem{hubItem, webItem},
		ReadyProjects:      1,
		BlockedProjects:    1,
		PendingAttachments: 0,
		ReadyItems:         1,
		BlockedItems:       1,
		NewItems:           1,
		CreatedBy:          domain.RequestOwner,
	}
	if webReady {
		v.ReadyProjects = 2
		v.BlockedProjects = 0
		v.PendingAttachments = 1
		v.ReadyItems = 2
		v.BlockedItems = 0
		v.UnchangedItems = 1
		v.ChangedItems = 1
		v.NewItems = 0
	}
	v.Digest = domain.ComputeWaveVersionDigest(v)
	return v
}

func assertWaveDomainError(t *testing.T, err error, wantCode string) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != wantCode {
		t.Fatalf("expected domain error code %q, got %v", wantCode, err)
	}
}

func assertWaveConflictVersion(t *testing.T, err error, wantVersion int64) {
	t.Helper()
	var domErr *domain.Error
	if !errors.As(err, &domErr) || domErr.Code != "conflict" || domErr.CurrentVersion != wantVersion {
		t.Fatalf("expected conflict with current_version=%d, got %v", wantVersion, err)
	}
}

func waveTableCounts(t *testing.T, s *Store) (waves, versions, decisions, events, receipts int) {
	t.Helper()
	queries := []struct {
		sql string
		dst *int
	}{
		{"SELECT count(*) FROM waves", &waves},
		{"SELECT count(*) FROM wave_versions", &versions},
		{"SELECT count(*) FROM wave_decisions", &decisions},
		{"SELECT count(*) FROM wave_events", &events},
		{"SELECT count(*) FROM mutation_receipts", &receipts},
	}
	for _, q := range queries {
		if err := s.db.QueryRowContext(t.Context(), q.sql).Scan(q.dst); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	return waves, versions, decisions, events, receipts
}

func assertNoAutonomousQueueSideEffects(t *testing.T, s *Store) {
	t.Helper()
	queries := []struct {
		name string
		sql  string
	}{
		{"projects", "SELECT count(*) FROM projects"},
		{"tasks", "SELECT count(*) FROM tasks"},
		{"project_acp_bindings", "SELECT count(*) FROM project_acp_bindings"},
		{"work_requests", "SELECT count(*) FROM work_requests"},
		{"acp_assignments", "SELECT count(*) FROM acp_assignments"},
		{"background_operations", "SELECT count(*) FROM background_operations"},
	}
	for _, q := range queries {
		var count int
		if err := s.db.QueryRowContext(t.Context(), q.sql).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", q.name, err)
		}
		if count != 0 {
			t.Fatalf("wave operation unexpectedly wrote %d rows to %s", count, q.name)
		}
	}
}

func assertWaveTableColumnsSafe(t *testing.T, s *Store) {
	t.Helper()
	queries := []struct {
		table string
		sql   string
	}{
		{"waves", "SELECT name FROM pragma_table_info('waves')"},
		{"wave_versions", "SELECT name FROM pragma_table_info('wave_versions')"},
		{"wave_decisions", "SELECT name FROM pragma_table_info('wave_decisions')"},
		{"wave_events", "SELECT name FROM pragma_table_info('wave_events')"},
	}
	for _, q := range queries {
		rows, err := s.db.QueryContext(t.Context(), q.sql)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var col string
			if err := rows.Scan(&col); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			for _, forbidden := range []string{"command", "secret", "token", "home", "binary", "args", "env", "model"} {
				if strings.Contains(col, forbidden) {
					_ = rows.Close()
					t.Fatalf("table %s must not have column %q", q.table, col)
				}
			}
		}
		_ = rows.Close()
	}
}

func assertV34RollbackToV33(t *testing.T, path string) {
	t.Helper()
	orig := wavesSchema
	wavesSchema = orig + "\nBROKEN WAVES DDL;"
	failedStore, err := Open(t.Context(), path)
	wavesSchema = orig
	if err == nil {
		_ = failedStore.Close()
		t.Fatal("broken v34 migration unexpectedly succeeded")
	}

	rawDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	var userVersion, waveTables int
	if err := rawDB.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&userVersion); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name IN ('waves','wave_versions','wave_decisions','wave_events')").Scan(&waveTables); err != nil {
		t.Fatal(err)
	}
	if userVersion != 33 || waveTables != 0 {
		t.Fatalf("failed migration did not roll back cleanly: user_version=%d waveTables=%d", userVersion, waveTables)
	}
}

func seedV33Fixture(t *testing.T, path string) (reqID string, beforeSnap Snapshot, beforeEvents []Event, beforeReceipts []byte, beforeBindings []domain.ProjectACPBinding) {
	t.Helper()
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	proj, _ := seed(t, s)
	reqID = createStoreRequest(t, s, proj.ID, "Existing v33 request")
	binding := domain.ProjectACPBinding{
		ProjectID:             proj.ID,
		Version:               1,
		CanonicalRoot:         proj.RootPath,
		RepoCommonDir:         filepath.Join(proj.RootPath, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)},
		Developer:             domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)},
		MaxConcurrentRequests: 2,
	}
	if _, err := s.CreateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: "h-bind",
	}, binding); err != nil {
		t.Fatal(err)
	}
	beforeSnap, err = s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents, err = s.Events(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	beforeReceipts = receiptDump(t, s)
	beforeBindings, err = s.ListProjectACPBindings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a v33 database before waves tables existed.
	if _, err := s.db.ExecContext(t.Context(), `
		DROP TABLE wave_events;
		DROP TABLE wave_decisions;
		DROP TABLE wave_versions;
		DROP TABLE waves;
		PRAGMA user_version=33;
	`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return reqID, beforeSnap, beforeEvents, beforeReceipts, beforeBindings
}

func TestWavesV33UpgradePreservesDataAndRollsBackFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v33.sqlite")
	reqID, beforeSnap, beforeEvents, beforeReceipts, beforeBindings := seedV33Fixture(t, path)

	assertV34RollbackToV33(t, path)

	// Normal reopen upgrades cleanly to v34 preserving existing projects, tasks, requests, receipts, and bindings.
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("v33 -> v34 upgrade failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	var gotVersion int
	if err := reopened.db.QueryRowContext(t.Context(), "PRAGMA user_version").Scan(&gotVersion); err != nil || gotVersion != schemaVersion {
		t.Fatalf("expected user_version=%d after upgrade, got %d err=%v", schemaVersion, gotVersion, err)
	}
	assertWaveTableColumnsSafe(t, reopened)
	afterSnap, err := reopened.Snapshot(t.Context())
	if err != nil || !reflect.DeepEqual(beforeSnap, afterSnap) {
		t.Fatalf("v33 -> v34 upgrade altered snapshot: err=%v", err)
	}
	afterEvents, err := reopened.Events(t.Context())
	if err != nil || !reflect.DeepEqual(beforeEvents, afterEvents) {
		t.Fatalf("v33 -> v34 upgrade altered events: err=%v", err)
	}
	if string(beforeReceipts) != string(receiptDump(t, reopened)) {
		t.Fatal("v33 -> v34 upgrade altered mutation receipts")
	}
	afterBindings, err := reopened.ListProjectACPBindings(t.Context())
	if err != nil || !reflect.DeepEqual(beforeBindings, afterBindings) {
		t.Fatalf("v33 -> v34 upgrade altered bindings: err=%v", err)
	}
	if _, err := reopened.ReadRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.RequestOwner, Action: "show"}, RequestQuery{}); err != nil {
		t.Fatalf("v33 -> v34 upgrade lost existing request: %v", err)
	}
}

func TestWavesConflictsReapprovalIdempotencyAndActorEnforcement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "waves.sqlite")
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}

	v1 := sampleWaveVersion("Wave 1", false, "Implement HUB-2")
	hubProjID := v1.Projects[0].ProjectID

	created := assertWaveCreateAndReplay(t, s, v1)
	assertDecisionRequiresExactDigestAndNoWrite(t, s, created)
	assertConcurrentDialogApprovalRaceAndReplay(t, s, created)
	assertWaveV2SelectiveReapprovalAndReopen(t, s, path, created, hubProjID)
}

func assertWaveCreateAndReplay(t *testing.T, s *Store, v1 domain.WaveVersion) domain.WaveCreateReceipt {
	t.Helper()
	for _, actor := range []string{domain.Coordinator, uuid.NewV4().String()} {
		_, err := s.CreateWave(t.Context(), actor, Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "h-forged",
		}, v1)
		assertWaveDomainError(t, err, "forbidden")
	}

	createKey := uuid.NewV4().String()
	createMut := Mutation{Key: createKey, Method: "POST", Path: "/v1/waves", Hash: "create-v1"}
	res1, err := s.CreateWave(t.Context(), domain.RequestOwner, createMut, v1)
	if err != nil {
		t.Fatalf("CreateWave failed: %v", err)
	}
	if res1.Status != http.StatusCreated {
		t.Fatalf("status=%d", res1.Status)
	}
	replayRes, err := s.CreateWave(t.Context(), domain.RequestOwner, createMut, v1)
	if err != nil || string(replayRes.Body) != string(res1.Body) {
		t.Fatalf("idempotency replay mismatch: err=%v", err)
	}
	_, err = s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
		Key: createKey, Method: "POST", Path: "/v1/waves", Hash: "different-payload",
	}, v1)
	assertWaveDomainError(t, err, "conflict")

	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res1.Body, &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func assertDecisionRequiresExactDigestAndNoWrite(t *testing.T, s *Store, created domain.WaveCreateReceipt) {
	t.Helper()
	waveID := created.Wave.ID
	path := "/v1/waves/" + waveID + "/decisions"

	for _, actor := range []string{domain.Coordinator, uuid.NewV4().String()} {
		_, err := s.DecideWave(t.Context(), actor, waveID, Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: path, Hash: "d-forged",
		}, DecideWaveInput{
			ExpectedVersion: 1,
			ExpectedDigest:  created.Version.Digest,
			Decision:        domain.WaveDecisionApproved,
		})
		assertWaveDomainError(t, err, "forbidden")
	}

	// Empty expected_digest must be rejected for every decision kind even on the first decision.
	for _, kind := range []domain.WaveDecisionKind{domain.WaveDecisionApproved, domain.WaveDecisionRejected, domain.WaveDecisionCancelled} {
		_, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: path, Hash: "d-empty-" + string(kind),
		}, DecideWaveInput{
			ExpectedVersion: 1,
			ExpectedDigest:  "",
			Decision:        kind,
		})
		assertWaveDomainError(t, err, "invalid_request")
	}

	// Malformed expected_digest must fail with invalid_request.
	_, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: path, Hash: "d-malformed",
	}, DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  "not-a-64-hex-digest",
		Decision:        domain.WaveDecisionApproved,
	})
	assertWaveDomainError(t, err, "invalid_request")

	// Wrong 64-hex expected_digest must fail with conflict.
	_, err = s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: path, Hash: "d-bad-digest",
	}, DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  strings.Repeat("f", 64),
		Decision:        domain.WaveDecisionApproved,
	})
	assertWaveDomainError(t, err, "conflict")

	// Confirm none of the rejected attempts recorded a decision, event, or receipt.
	waves, versions, decisions, events, receipts := waveTableCounts(t, s)
	if waves != 1 || versions != 1 || decisions != 0 || events != 1 || receipts != 1 {
		t.Fatalf("rejected decisions leaked state: waves=%d versions=%d decisions=%d events=%d receipts=%d",
			waves, versions, decisions, events, receipts)
	}
}

func assertConcurrentDialogApprovalRaceAndReplay(t *testing.T, s *Store, created domain.WaveCreateReceipt) {
	t.Helper()
	waveID := created.Wave.ID
	path := "/v1/waves/" + waveID + "/decisions"

	var wg sync.WaitGroup
	wins := 0
	conflicts := 0
	var mu sync.Mutex
	var firstDecision domain.WaveDecision
	var winningKey string
	var winningBody []byte
	for i, key := range []string{uuid.NewV4().String(), uuid.NewV4().String()} {
		wg.Add(1)
		go func(idx int, k string) {
			defer wg.Done()
			r, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
				Key: k, Method: "POST", Path: path, Hash: "approve-v1",
			}, DecideWaveInput{
				ExpectedVersion: 1,
				ExpectedDigest:  created.Version.Digest,
				Decision:        domain.WaveDecisionApproved,
				Comment:         "approve wave v1",
			})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				wins++
				winningKey = k
				winningBody = r.Body
				_ = json.Unmarshal(r.Body, &firstDecision)
				return
			}
			var domErr *domain.Error
			if errors.As(err, &domErr) && domErr.Code == "conflict" {
				conflicts++
			} else {
				t.Errorf("dialog %d unexpected error: %v", idx, err)
			}
		}(i, key)
	}
	wg.Wait()
	if wins != 1 || conflicts != 1 {
		t.Fatalf("expected 1 win and 1 conflict between two dialogs, got wins=%d conflicts=%d", wins, conflicts)
	}
	authByKey := map[string]domain.WaveAuthorizedItem{}
	for _, item := range firstDecision.AuthorizedItems {
		authByKey[item.ItemKey] = item
	}
	if authByKey["HUB-2"].Scope != domain.WaveAuthAdmit || authByKey["WEB-1"].Scope != domain.WaveAuthBlockedSkipped {
		t.Fatalf("unexpected v1 authorized items: %+v", firstDecision.AuthorizedItems)
	}

	// Simulate lost response after commit: exact UUID + payload hash replays the saved decision receipt.
	replayRes, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: winningKey, Method: "POST", Path: path, Hash: "approve-v1",
	}, DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  created.Version.Digest,
		Decision:        domain.WaveDecisionApproved,
		Comment:         "approve wave v1",
	})
	if err != nil || replayRes.Status != http.StatusCreated || string(replayRes.Body) != string(winningBody) {
		t.Fatalf("lost-response exact UUID replay mismatch: status=%d err=%v", replayRes.Status, err)
	}

	// Reusing the same UUID with modified payload must explicitly fail with conflict.
	_, err = s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: winningKey, Method: "POST", Path: path, Hash: "approve-v1-modified",
	}, DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  created.Version.Digest,
		Decision:        domain.WaveDecisionApproved,
		Comment:         "modified comment",
	})
	assertWaveDomainError(t, err, "conflict")

	// Still only 1 decision and 2 events (created + decided), and zero queued work.
	_, _, decisions, events, _ := waveTableCounts(t, s)
	if decisions != 1 || events != 2 {
		t.Fatalf("replay altered history counts: decisions=%d events=%d", decisions, events)
	}
	view, err := s.GetWaveView(t.Context(), waveID)
	if err != nil {
		t.Fatal(err)
	}
	assertWaveDecisionEventAuthorized(t, view.Events, map[int64]int{1: 1})
	assertNoAutonomousQueueSideEffects(t, s)
}

func assertWaveV2SelectiveReapprovalAndReopen(t *testing.T, s *Store, path string, created domain.WaveCreateReceipt, hubProjID string) {
	t.Helper()
	waveID := created.Wave.ID
	v2 := sampleWaveVersion("Wave 1", true, "Implement HUB-2")
	v2.Projects[0].ProjectID = hubProjID
	v2.Projects[0].ConditionDigest = domain.ComputeWaveProjectConditionDigest(v2.Projects[0])
	v2.Items[0].ConditionDigest = domain.ComputeWaveItemConditionDigest(v2.Items[0], v2.Projects[0].ConditionDigest)
	v2.Digest = domain.ComputeWaveVersionDigest(v2)

	_, err := s.AppendWaveVersion(t.Context(), domain.Coordinator, waveID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/versions", Hash: "v2-forged",
	}, 1, 1, v2)
	assertWaveDomainError(t, err, "forbidden")

	_, err = s.AppendWaveVersion(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/versions", Hash: "v2-stale-approved",
	}, 1, 0, v2)
	assertWaveDomainError(t, err, "conflict")

	v2Key := uuid.NewV4().String()
	v2Mut := Mutation{Key: v2Key, Method: "POST", Path: "/v1/waves/" + waveID + "/versions", Hash: "v2-ok"}
	v2Res, err := s.AppendWaveVersion(t.Context(), domain.RequestOwner, waveID, v2Mut, 1, 1, v2)
	if err != nil {
		t.Fatalf("AppendWaveVersion failed: %v", err)
	}
	v2Replay, err := s.AppendWaveVersion(t.Context(), domain.RequestOwner, waveID, v2Mut, 1, 1, v2)
	if err != nil || string(v2Replay.Body) != string(v2Res.Body) {
		t.Fatalf("AppendWaveVersion exact UUID replay mismatch: err=%v", err)
	}
	_, err = s.AppendWaveVersion(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: v2Key, Method: "POST", Path: "/v1/waves/" + waveID + "/versions", Hash: "v2-modified",
	}, 1, 1, v2)
	assertWaveDomainError(t, err, "conflict")

	var savedV2 domain.WaveVersion
	if err := json.Unmarshal(v2Res.Body, &savedV2); err != nil {
		t.Fatal(err)
	}

	// Stale expected_version with valid digest must fail with conflict reporting current_version=2.
	_, err = s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/decisions", Hash: "stale-v1",
	}, DecideWaveInput{
		ExpectedVersion: 1,
		ExpectedDigest:  created.Version.Digest,
		Decision:        domain.WaveDecisionApproved,
	})
	assertWaveConflictVersion(t, err, 2)

	v2DecRes, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/decisions", Hash: "approve-v2",
	}, DecideWaveInput{ExpectedVersion: 2, ExpectedDigest: savedV2.Digest, Decision: domain.WaveDecisionApproved})
	if err != nil {
		t.Fatalf("DecideWave v2 failed: %v", err)
	}
	var dec2 domain.WaveDecision
	if err := json.Unmarshal(v2DecRes.Body, &dec2); err != nil {
		t.Fatal(err)
	}
	auth2 := map[string]domain.WaveAuthorizedItem{}
	for _, item := range dec2.AuthorizedItems {
		auth2[item.ItemKey] = item
	}
	if auth2["HUB-2"].Scope != domain.WaveAuthKeepExisting || auth2["HUB-2"].CarryOverFromVersion != 1 {
		t.Fatalf("expected unchanged HUB-2 to keep_existing from v1, got %+v", auth2["HUB-2"])
	}
	if auth2["WEB-1"].Scope != domain.WaveAuthAdmit || auth2["WEB-1"].CarryOverFromVersion != 0 {
		t.Fatalf("expected newly ready WEB-1 to be admit, got %+v", auth2["WEB-1"])
	}
	assertNoAutonomousQueueSideEffects(t, s)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	assertWaveReopenedDurability(t, path, waveID)
}

func assertWaveReopenedDurability(t *testing.T, path, waveID string) {
	t.Helper()
	reopened, err := Open(t.Context(), path)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	list, err := reopened.ListWaves(t.Context())
	if err != nil || len(list) != 1 || list[0].CurrentVersion != 2 || list[0].LatestDecisionVersion != 2 {
		t.Fatalf("unexpected ListWaves after reopen: list=%+v err=%v", list, err)
	}
	view, err := reopened.GetWaveView(t.Context(), waveID)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Versions) != 2 || len(view.Decisions) != 2 || len(view.Events) != 4 {
		t.Fatalf("unexpected history counts after reopen: versions=%d decisions=%d events=%d",
			len(view.Versions), len(view.Decisions), len(view.Events))
	}
	assertWaveDecisionEventAuthorized(t, view.Events, map[int64]int{1: 1, 2: 2})
}

func assertWaveDecisionEventAuthorized(t *testing.T, events []domain.WaveEvent, wantByVersion map[int64]int) {
	t.Helper()
	got := map[int64]int{}
	for _, ev := range events {
		if ev.Action != domain.WaveEventDecided {
			continue
		}
		if _, dup := got[ev.WaveVersion]; dup {
			t.Fatalf("duplicate %s event for wave_version=%d", domain.WaveEventDecided, ev.WaveVersion)
		}
		raw, ok := ev.Detail["authorized"].(float64)
		if !ok {
			t.Fatalf("missing numeric detail.authorized in %s event for wave_version=%d: %+v", domain.WaveEventDecided, ev.WaveVersion, ev.Detail)
		}
		got[ev.WaveVersion] = int(raw)
	}
	if !reflect.DeepEqual(got, wantByVersion) {
		t.Fatalf("unexpected %s detail.authorized by version: got=%v want=%v", domain.WaveEventDecided, got, wantByVersion)
	}
}

func mustCreateSampleWave(t *testing.T, s *Store, title string) domain.WaveCreateReceipt {
	t.Helper()
	v1 := sampleWaveVersion(title, false, "Goal")
	res, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "create-" + title,
	}, v1)
	if err != nil {
		t.Fatal(err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}
	return created
}

func assertWaveCountsEqual(t *testing.T, s *Store, wantWaves, wantVersions, wantDecisions, wantEvents, wantReceipts int) {
	t.Helper()
	waves, versions, decisions, events, receipts := waveTableCounts(t, s)
	if waves != wantWaves || versions != wantVersions || decisions != wantDecisions || events != wantEvents || receipts != wantReceipts {
		t.Fatalf("unexpected table counts: got (%d,%d,%d,%d,%d) want (%d,%d,%d,%d,%d)",
			waves, versions, decisions, events, receipts,
			wantWaves, wantVersions, wantDecisions, wantEvents, wantReceipts)
	}
}

func TestWavesMutationAtomicityOnInjectedFailure(t *testing.T) {
	triggers := []struct {
		name string
		ddl  string
	}{
		{"wave_events", "CREATE TRIGGER fail_wave_op BEFORE INSERT ON wave_events BEGIN SELECT RAISE(ABORT,'injected failure'); END"},
		{"mutation_receipts", "CREATE TRIGGER fail_wave_op BEFORE INSERT ON mutation_receipts BEGIN SELECT RAISE(ABORT,'injected failure'); END"},
	}
	for _, trig := range triggers {
		t.Run("create_"+trig.name, func(t *testing.T) {
			s := openTest(t)
			if _, err := s.db.ExecContext(t.Context(), trig.ddl); err != nil {
				t.Fatal(err)
			}
			v1 := sampleWaveVersion("Atomic Create", false, "Goal")
			if _, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
				Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "create-fail",
			}, v1); err == nil {
				t.Fatalf("CreateWave unexpectedly succeeded despite trigger on %s", trig.name)
			}
			assertWaveCountsEqual(t, s, 0, 0, 0, 0, 0)
		})

		t.Run("decide_"+trig.name, func(t *testing.T) {
			s := openTest(t)
			created := mustCreateSampleWave(t, s, "Atomic Decide")
			if _, err := s.db.ExecContext(t.Context(), trig.ddl); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DecideWave(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
				Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + created.Wave.ID + "/decisions", Hash: "decide-fail",
			}, DecideWaveInput{
				ExpectedVersion: 1,
				ExpectedDigest:  created.Version.Digest,
				Decision:        domain.WaveDecisionApproved,
			}); err == nil {
				t.Fatalf("DecideWave unexpectedly succeeded despite trigger on %s", trig.name)
			}
			assertWaveCountsEqual(t, s, 1, 1, 0, 1, 1)
			view, err := s.GetWaveView(t.Context(), created.Wave.ID)
			if err != nil {
				t.Fatal(err)
			}
			if view.Wave.LatestDecisionID != "" || view.Wave.LatestDecisionVersion != 0 || view.Wave.LatestDecisionKind != "" {
				t.Fatalf("failed DecideWave mutated wave header: %+v", view.Wave)
			}
		})

		t.Run("append_"+trig.name, func(t *testing.T) {
			s := openTest(t)
			created := mustCreateSampleWave(t, s, "Atomic Append")
			if _, err := s.db.ExecContext(t.Context(), trig.ddl); err != nil {
				t.Fatal(err)
			}
			v2 := sampleWaveVersion("Atomic Append v2", true, "Goal")
			if _, err := s.AppendWaveVersion(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
				Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + created.Wave.ID + "/versions", Hash: "append-fail",
			}, 1, 0, v2); err == nil {
				t.Fatalf("AppendWaveVersion unexpectedly succeeded despite trigger on %s", trig.name)
			}
			assertWaveCountsEqual(t, s, 1, 1, 0, 1, 1)
			view, err := s.GetWaveView(t.Context(), created.Wave.ID)
			if err != nil {
				t.Fatal(err)
			}
			if view.Wave.CurrentVersion != 1 || view.Wave.Title != "Atomic Append" {
				t.Fatalf("failed AppendWaveVersion mutated wave header: %+v", view.Wave)
			}
		})
	}
}

func TestWaveStructuralValidationRevisionsAndCycles(t *testing.T) {
	s := openTest(t)

	// Valid SHA-256 (64-hex) revisions and acyclic dependencies are accepted.
	validSHA256 := strings.Repeat("c", 64)
	validVer := sampleWaveVersion("SHA256 Wave", true, "Goal")
	validVer.Projects[0].ObservedHead = validSHA256
	validVer.Projects[0].ObjectFormat = "sha256"
	validVer.Projects[0].ConditionDigest = domain.ComputeWaveProjectConditionDigest(validVer.Projects[0])
	validVer.Items[0].ExpectedBaseRevision = validSHA256
	validVer.Items[0].ConditionDigest = domain.ComputeWaveItemConditionDigest(validVer.Items[0], validVer.Projects[0].ConditionDigest)
	validVer.Items[1].DependsOn = []string{"HUB-2"}
	validVer.Items[1].MergeConditions = []domain.WaveMergeCondition{{
		TargetBranch:      "main",
		RequiredRevisions: []string{validSHA256},
		RequiredItemKeys:  []string{"HUB-2"},
	}}
	validVer.Items[1].ConditionDigest = domain.ComputeWaveItemConditionDigest(
		validVer.Items[1], validVer.Projects[1].ConditionDigest, map[string]string{"HUB-2": validVer.Items[0].ConditionDigest},
	)
	validVer.Digest = domain.ComputeWaveVersionDigest(validVer)
	if err := domain.ValidateWaveVersionStructural(validVer); err != nil {
		t.Fatalf("valid SHA-256 wave rejected: %v", err)
	}

	// Transitive prerequisite digest change invalidates dependent item digest.
	changedPrereqDigest := domain.ComputeWaveItemConditionDigest(
		validVer.Items[1], validVer.Projects[1].ConditionDigest, map[string]string{"HUB-2": strings.Repeat("9", 64)},
	)
	if changedPrereqDigest == validVer.Items[1].ConditionDigest {
		t.Fatal("prerequisite condition digest change did not alter dependent item digest")
	}

	cases := []struct {
		name   string
		mutate func(*domain.WaveVersion)
	}{
		{
			name:   "invalid_observed_head",
			mutate: func(v *domain.WaveVersion) { v.Projects[0].ObservedHead = "HEAD" },
		},
		{
			name:   "uppercase_expected_base_revision",
			mutate: func(v *domain.WaveVersion) { v.Items[0].ExpectedBaseRevision = strings.Repeat("A", 40) },
		},
		{
			name: "invalid_merge_required_revision",
			mutate: func(v *domain.WaveVersion) {
				v.Items[0].MergeConditions = []domain.WaveMergeCondition{{
					TargetBranch:      "main",
					RequiredRevisions: []string{"deadbeef"},
				}}
			},
		},
		{
			name: "merge_condition_grants_merge_or_push",
			mutate: func(v *domain.WaveVersion) {
				v.Items[0].MergeConditions = []domain.WaveMergeCondition{{
					TargetBranch:      "main",
					GrantsMergeOrPush: true,
				}}
			},
		},
		{
			name:   "unknown_depends_on",
			mutate: func(v *domain.WaveVersion) { v.Items[0].DependsOn = []string{"NO-SUCH-ITEM"} },
		},
		{
			name:   "self_depends_on",
			mutate: func(v *domain.WaveVersion) { v.Items[0].DependsOn = []string{"HUB-2"} },
		},
		{
			name: "direct_depends_on_cycle",
			mutate: func(v *domain.WaveVersion) {
				v.Items[0].DependsOn = []string{"WEB-1"}
				v.Items[1].DependsOn = []string{"HUB-2"}
			},
		},
		{
			name: "cross_merge_condition_cycle",
			mutate: func(v *domain.WaveVersion) {
				v.Items[0].DependsOn = []string{"WEB-1"}
				v.Items[1].MergeConditions = []domain.WaveMergeCondition{{
					TargetBranch:     "main",
					RequiredItemKeys: []string{"HUB-2"},
				}}
			},
		},
		{
			name: "invalid_inline_role_version",
			mutate: func(v *domain.WaveVersion) {
				v.Projects[0].InlineRoleVersions = &domain.WaveRoleVersions{Coordinator: "not-hex"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := sampleWaveVersion("Invalid "+tc.name, true, "Goal")
			tc.mutate(&bad)
			bad.Digest = domain.ComputeWaveVersionDigest(bad)
			_, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
				Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "bad-" + tc.name,
			}, bad)
			assertWaveDomainError(t, err, "invalid_request")
		})
	}
	assertWaveCountsEqual(t, s, 0, 0, 0, 0, 0)
}

func TestWavesDecideWithGuardRejectsConcurrentMutationsAndPreservesReplay(t *testing.T) {
	s := openTest(t)
	proj, _ := seed(t, s)
	binding := domain.ProjectACPBinding{
		ProjectID:             proj.ID,
		Version:               1,
		CanonicalRoot:         proj.RootPath,
		RepoCommonDir:         filepath.Join(proj.RootPath, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)},
		Developer:             domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)},
		MaxConcurrentRequests: 2,
	}
	if _, err := s.CreateProjectACPBinding(t.Context(), Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach", Hash: proj.ID,
	}, binding); err != nil {
		t.Fatal(err)
	}
	allowPublish := true
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0, PublishBranch: &allowPublish,
	}); err != nil {
		t.Fatal(err)
	}
	_, _, _, repoDigest, err := s.LoadWaveEvaluationContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	v1 := sampleWaveVersion("Guarded Wave", false, "Guard goal")
	v1.Projects[0].ProjectID = proj.ID
	v1.Projects[0].Name = proj.Name
	v1.Projects[0].Description = proj.Description
	v1.Projects[0].RootPath = proj.RootPath
	v1.Projects[0].ReviewMode = proj.EffectiveReviewMode()
	v1.Projects[0].DeliveryPermissions = domain.DeliveryPermissions{PublishBranch: true}
	v1.Projects[0].InlineRoleVersions = &domain.WaveRoleVersions{Coordinator: strings.Repeat("a", 64), Developer: strings.Repeat("b", 64)}
	v1.Projects[0].ConditionDigest = domain.ComputeWaveProjectConditionDigest(v1.Projects[0])
	v1.Items[0].ConditionDigest = domain.ComputeWaveItemConditionDigest(v1.Items[0], v1.Projects[0].ConditionDigest)
	v1.Digest = domain.ComputeWaveVersionDigest(v1)

	res, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "guard-create",
	}, v1)
	if err != nil {
		t.Fatal(err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"

	baseGuard := func(fresh bool) *WaveDecisionCommitGuard {
		return &WaveDecisionCommitGuard{
			CheckRuntimeFresh: func() bool { return fresh },
			Projects: []WaveProjectCommitSnapshot{{
				ProjectKey:          "HUB",
				Kind:                domain.WaveProjectExisting,
				ProjectID:           proj.ID,
				Name:                proj.Name,
				Description:         proj.Description,
				RootPath:            proj.RootPath,
				ReviewMode:          proj.EffectiveReviewMode(),
				DeliveryPermissions: domain.DeliveryPermissions{PublishBranch: true},
				HasDurableBinding:   true,
				DurableBinding:      binding,
			}},
			RepoStateDigest: repoDigest,
		}
	}

	// 1. Stale runtime generation fails with conflict and writes nothing.
	_, err = s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: decPath, Hash: "stale-rt",
	}, DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved}, baseGuard(false))
	assertWaveConflictVersion(t, err, 1)

	// 1b. Stale environment guard fails on initial check and on pre-commit recheck without writing state.
	envInitialFail := baseGuard(true)
	envInitialFail.CheckEnvFresh = func() bool { return false }
	_, err = s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: decPath, Hash: "stale-env-initial",
	}, DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved}, envInitialFail)
	assertWaveConflictVersion(t, err, 1)

	envPreCommitCalls := 0
	envPreCommitFail := baseGuard(true)
	envPreCommitFail.CheckEnvFresh = func() bool {
		envPreCommitCalls++
		return envPreCommitCalls == 1
	}
	_, err = s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: decPath, Hash: "stale-env-precommit",
	}, DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved}, envPreCommitFail)
	assertWaveConflictVersion(t, err, 1)
	if envPreCommitCalls != 2 {
		t.Fatalf("expected CheckEnvFresh called twice (entry + pre-commit), got %d", envPreCommitCalls)
	}

	// 2. Revoking project delivery permission before commit fails with conflict and writes nothing.
	revokePublish := false
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), SetProjectDeliveryPolicyInput{
		ExpectedVersion: 1, PublishBranch: &revokePublish,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: decPath, Hash: "revoked-perm",
	}, DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved}, baseGuard(true))
	assertWaveConflictVersion(t, err, 1)

	view, err := s.GetWaveView(t.Context(), created.Wave.ID)
	if err != nil || len(view.Decisions) != 0 || len(view.Events) != 1 {
		t.Fatalf("rejected guarded decisions leaked state: view=%+v err=%v", view, err)
	}

	// 3. Matching guard commits cleanly, preserves InlineRoleVersions, and replays even when guard later turns false.
	goodGuard := baseGuard(true)
	goodGuard.Projects[0].DeliveryPermissions = domain.DeliveryPermissions{}
	winKey := uuid.NewV4().String()
	winMut := Mutation{Key: winKey, Method: "POST", Path: decPath, Hash: "win-guard"}
	winIn := DecideWaveInput{ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved}
	decRes, err := s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, winMut, winIn, goodGuard)
	if err != nil {
		t.Fatalf("DecideWaveWithGuard matching guard failed: %v", err)
	}
	var dec domain.WaveDecision
	if err := json.Unmarshal(decRes.Body, &dec); err != nil {
		t.Fatal(err)
	}
	if dec.AuthorizedAttachments[0].InlineRoleVersions == nil ||
		dec.AuthorizedAttachments[0].InlineRoleVersions.Coordinator != strings.Repeat("a", 64) {
		t.Fatalf("expected InlineRoleVersions propagated to WaveAuthorizedAttachment, got %+v", dec.AuthorizedAttachments[0])
	}

	driftGuard := baseGuard(false)
	driftGuard.CheckEnvFresh = func() bool { return false }
	replayRes, err := s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, winMut, winIn, driftGuard)
	if err != nil || string(replayRes.Body) != string(decRes.Body) {
		t.Fatalf("exact UUID replay after drift failed: err=%v", err)
	}
}

func buildLargeWaveVersion(versionNum int, goalPrefix string) domain.WaveVersion {
	proj := domain.WaveProjectSpec{
		Key:                   "BIG",
		Kind:                  domain.WaveProjectExisting,
		ProjectID:             uuid.NewV4().String(),
		Name:                  "BIG",
		RootPath:              "/tmp/big",
		RepoCommonDir:         "/tmp/big/.git",
		ObjectFormat:          "sha1",
		ObservedHead:          strings.Repeat("a", 40),
		ReviewMode:            domain.ReviewModeCoordinator,
		ReviewRequired:        false,
		BindingSource:         "durable",
		MaxConcurrentRequests: 1,
		SharedRepoGroupLimit:  1,
		Profiles: domain.WaveProfileSet{
			Coordinator: &domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)},
			Developer:   &domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)},
		},
		DeliveryScope: domain.RuntimeDeliveryScopeLocal,
		Status:        domain.WavePreviewReady,
		Blockers:      []domain.WaveBlocker{},
	}
	proj.ConditionDigest = domain.ComputeWaveProjectConditionDigest(proj)
	goalBody := strings.Repeat("x", 16000)
	items := make([]domain.WaveWorkItem, 15)
	for i := range 15 {
		item := domain.WaveWorkItem{
			Key:             fmt.Sprintf("BIG-%d", i+1),
			ProjectKey:      "BIG",
			Goal:            fmt.Sprintf("%s-v%02d-i%02d-%s", goalPrefix, versionNum, i+1, goalBody),
			DependsOn:       []string{},
			MergeConditions: []domain.WaveMergeCondition{},
			Permissions: domain.WavePermissionSummary{
				DeliveryScope: domain.RuntimeDeliveryScopeLocal,
			},
			Limits: domain.WaveLimitSummary{
				ProjectMaxConcurrent:    1,
				SharedRepoMaxConcurrent: 1,
				RepoCommonDir:           "/tmp/big/.git",
			},
			Status:          domain.WavePreviewReady,
			Blockers:        []domain.WaveBlocker{},
			ReapprovalState: domain.WaveReapprovalNew,
		}
		item.ConditionDigest = domain.ComputeWaveItemConditionDigest(item, proj.ConditionDigest)
		items[i] = item
	}
	v := domain.WaveVersion{
		Version:       0,
		Title:         fmt.Sprintf("Large Wave v%d", versionNum),
		Projects:      []domain.WaveProjectSpec{proj},
		Items:         items,
		ReadyProjects: 1,
		ReadyItems:    len(items),
		NewItems:      len(items),
		CreatedBy:     domain.RequestOwner,
	}
	v.Digest = domain.ComputeWaveVersionDigest(v)
	return v
}

func seedLarge18VersionWave(t *testing.T, s *Store) (waveID, lastDigest string) {
	t.Helper()
	v1 := buildLargeWaveVersion(1, "goal")
	res, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "large-v1",
	}, v1)
	if err != nil {
		t.Fatal(err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}
	waveID = created.Wave.ID
	lastDigest = created.Version.Digest
	for ver := 2; ver <= 18; ver++ {
		if ver == 2 || ver == 10 {
			if _, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
				Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/decisions", Hash: fmt.Sprintf("dec-%d", ver-1),
			}, DecideWaveInput{
				ExpectedVersion: int64(ver - 1),
				ExpectedDigest:  lastDigest,
				Decision:        domain.WaveDecisionRejected,
			}); err != nil {
				t.Fatalf("DecideWave v%d failed: %v", ver-1, err)
			}
		}
		nextVer := buildLargeWaveVersion(ver, "goal")
		vRes, err := s.AppendWaveVersion(t.Context(), domain.RequestOwner, waveID, Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/versions", Hash: fmt.Sprintf("large-v%d", ver),
		}, int64(ver-1), 0, nextVer)
		if err != nil {
			t.Fatalf("AppendWaveVersion v%d failed: %v", ver, err)
		}
		var saved domain.WaveVersion
		if err := json.Unmarshal(vRes.Body, &saved); err != nil {
			t.Fatal(err)
		}
		lastDigest = saved.Digest
	}
	return waveID, lastDigest
}

func assertStoreWaveVersionsFullWalk(t *testing.T, s *Store, waveID string) {
	t.Helper()
	seenVersions := make(map[int64]bool)
	var after int64
	for {
		page, err := s.GetWaveViewPage(t.Context(), waveID, WaveViewQuery{
			VersionsAfter: after, VersionsLimit: 10, HasVersionsLimit: true,
			DecisionsLimit: 0, HasDecisionsLimit: true,
			EventsLimit: 0, HasEventsLimit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if page.CurrentVersion.Version != 18 {
			t.Fatalf("page altered CurrentVersion to v%d", page.CurrentVersion.Version)
		}
		for _, v := range page.Versions {
			if seenVersions[v.Version] {
				t.Fatalf("duplicate version v%d across pages", v.Version)
			}
			seenVersions[v.Version] = true
		}
		if !page.HasMoreVersions {
			if page.NextVersionsAfter != 0 {
				t.Fatalf("expected next_versions_after=0 on final page, got %d", page.NextVersionsAfter)
			}
			break
		}
		if page.NextVersionsAfter <= after {
			t.Fatalf("cursor did not advance: after=%d next=%d", after, page.NextVersionsAfter)
		}
		after = page.NextVersionsAfter
	}
	if len(seenVersions) != 18 {
		t.Fatalf("expected all 18 versions across pages, got %d", len(seenVersions))
	}
}

func TestGetWaveViewPageBoundedOver4MiB(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// Persist 18 versions, each with 15 x ~16 KiB ASCII goals (~250 KiB each; >4.5 MiB total).
	waveID, lastDigest := seedLarge18VersionWave(t, s)

	// Default bounded view stays well below 4 MiB and still returns authoritative v18 in CurrentVersion.
	first, err := s.GetWaveView(t.Context(), waveID)
	if err != nil {
		t.Fatal(err)
	}
	if first.CurrentVersion.Version != 18 || first.CurrentVersion.Digest != lastDigest {
		t.Fatalf("expected CurrentVersion v18 digest=%s, got v%d digest=%s", lastDigest, first.CurrentVersion.Version, first.CurrentVersion.Digest)
	}
	if !first.HasMoreVersions || first.NextVersionsAfter <= 0 || len(first.Versions) >= 18 {
		t.Fatalf("expected byte-bounded first versions page, got len=%d hasMore=%v next=%d", len(first.Versions), first.HasMoreVersions, first.NextVersionsAfter)
	}
	encodedFirst, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	if len(encodedFirst) >= 3*1024*1024 {
		t.Fatalf("default bounded wave view unexpectedly large: %d bytes", len(encodedFirst))
	}

	// limit=0 returns CurrentVersion with empty history slices and accurate has_more flags.
	curOnly, err := s.GetWaveViewPage(t.Context(), waveID, WaveViewQuery{
		VersionsLimit: 0, HasVersionsLimit: true,
		DecisionsLimit: 0, HasDecisionsLimit: true,
		EventsLimit: 0, HasEventsLimit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if curOnly.CurrentVersion.Version != 18 || len(curOnly.Versions) != 0 || len(curOnly.Decisions) != 0 || len(curOnly.Events) != 0 {
		t.Fatalf("limit=0 returned unexpected slices: ver=%d dec=%d ev=%d", len(curOnly.Versions), len(curOnly.Decisions), len(curOnly.Events))
	}
	if !curOnly.HasMoreVersions || !curOnly.HasMoreDecisions || !curOnly.HasMoreEvents {
		t.Fatalf("limit=0 must report has_more=true when history exists: v=%v d=%v e=%v", curOnly.HasMoreVersions, curOnly.HasMoreDecisions, curOnly.HasMoreEvents)
	}

	assertStoreWaveVersionsFullWalk(t, s, waveID)

	// Invalid cursors/limits fail with invalid_request.
	for _, bad := range []WaveViewQuery{
		{VersionsAfter: -1},
		{DecisionsAfter: -1},
		{EventsAfter: -1},
		{VersionsLimit: MaxWaveVersionsLimit + 1, HasVersionsLimit: true},
		{DecisionsLimit: MaxWaveDecisionsLimit + 1, HasDecisionsLimit: true},
		{EventsLimit: MaxWaveEventsLimit + 1, HasEventsLimit: true},
	} {
		_, err := s.GetWaveViewPage(t.Context(), waveID, bad)
		assertWaveDomainError(t, err, "invalid_request")
	}
}

func assertWaveWorkHasPinnedActive(t *testing.T, work []WaveRepoWorkEntry, projectID, repoDir string) {
	t.Helper()
	for _, w := range work {
		if w.ProjectID == projectID && w.Active && w.PinnedRepoDir == repoDir {
			return
		}
	}
	t.Fatalf("expected active pinned work (%s, %s), got %+v", projectID, repoDir, work)
}

func assertWaveWorkNoClaimIDLeak(t *testing.T, work []WaveRepoWorkEntry, claimIDs ...string) {
	t.Helper()
	rawWork, _ := json.Marshal(work)
	for _, id := range claimIDs {
		if strings.Contains(string(rawWork), id) {
			t.Fatalf("WaveRepoWorkEntry leaked claim ID %q: %s", id, rawWork)
		}
	}
}

func assertDecideWaveRejectsLateClaimPin(
	t *testing.T,
	s *Store,
	projMain, projLinked, projOther, rootMain, rootNewLinked, rootOther, sharedCommon, otherCommon, staleDigest string,
) {
	t.Helper()
	v1 := sampleWaveVersion("Active claim guard", false, "Main work")
	v1.Projects[0].ProjectID = projMain
	v1.Projects[0].Name = "proj-" + rootMain
	v1.Projects[0].RootPath = rootMain
	v1.Projects[0].ReviewMode = domain.ReviewModeRevmux
	v1.Projects[0].ConditionDigest = domain.ComputeWaveProjectConditionDigest(v1.Projects[0])
	v1.Items[0].ConditionDigest = domain.ComputeWaveItemConditionDigest(v1.Items[0], v1.Projects[0].ConditionDigest)
	v1.Digest = domain.ComputeWaveVersionDigest(v1)
	res, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "claim-guard-create",
	}, v1)
	if err != nil {
		t.Fatal(err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}

	rLate := createStoreRequest(t, s, projLinked, "Late active claim on sharedCommon")
	aLate := mustClaimACPWork(t, s, projLinked, ProjectWorkClaimOptions{
		MaxConcurrent:     1,
		ProjectLimits:     map[string]int{projMain: 2, projLinked: 1, projOther: 1},
		ProjectRepoDirs:   map[string]string{projMain: sharedCommon, projLinked: sharedCommon, projOther: otherCommon},
		WorkspaceRepoDirs: map[string]string{rootMain: sharedCommon, rootNewLinked: sharedCommon, rootOther: otherCommon},
	}, rLate, domain.Coordinator)
	defer func() { _ = s.ReleaseACPSetup(t.Context(), aLate, "", ACPTurnStart{}) }()

	decKey := uuid.NewV4().String()
	decPath := "/v1/waves/" + created.Wave.ID + "/decisions"
	_, err = s.DecideWaveWithGuard(t.Context(), domain.RequestOwner, created.Wave.ID, Mutation{
		Key: decKey, Method: "POST", Path: decPath, Hash: "late-claim-decide",
	}, DecideWaveInput{
		ExpectedVersion: 1, ExpectedDigest: created.Version.Digest, Decision: domain.WaveDecisionApproved,
	}, &WaveDecisionCommitGuard{
		RepoStateDigest: staleDigest,
	})
	assertWaveDomainError(t, err, "conflict")
	if _, found, err := s.LookupMutationReceipt(t.Context(), Mutation{Key: decKey, Method: "POST", Path: decPath, Hash: "any"}); err != nil || found {
		t.Fatalf("stale claim-pin conflict leaked receipt: found=%v err=%v", found, err)
	}
}

func TestWavesActiveClaimPinPriorityMultipleClaimsAndCommitGuard(t *testing.T) {
	s := openTest(t)
	base := t.TempDir()
	rootMain, rootLinked, rootNewLinked, rootOther := base+"/main", base+"/linked", base+"/new-linked", base+"/other"
	sharedCommon, altCommon, newLinkedCommon, otherCommon := base+"/shared.git", base+"/alt.git", base+"/new-linked.git", base+"/other.git"

	projMain := addStoreProject(t, s, rootMain, domain.ReviewModeRevmux)
	projLinked := addStoreProject(t, s, rootLinked, domain.ReviewModeCoordinator)
	projOther := addStoreProject(t, s, rootOther, domain.ReviewModeCoordinator)
	bindStoreTestProject(t, s, projMain, rootMain, sharedCommon, 2)
	bindStoreTestProject(t, s, projOther, rootOther, otherCommon, 1)

	rLinked1 := createStoreRequest(t, s, projLinked, "Setup 1 on sharedCommon")
	rLinked2 := createStoreRequest(t, s, projLinked, "Setup 2 on altCommon")
	a1 := mustClaimACPWork(t, s, projLinked, ProjectWorkClaimOptions{
		MaxConcurrent:     2,
		ProjectLimits:     map[string]int{projMain: 2, projLinked: 1, projOther: 1},
		ProjectRepoDirs:   map[string]string{projMain: sharedCommon, projLinked: sharedCommon, projOther: otherCommon},
		WorkspaceRepoDirs: map[string]string{rootMain: sharedCommon, rootLinked: sharedCommon, rootOther: otherCommon},
	}, rLinked1, domain.Coordinator)
	a2 := mustClaimACPWork(t, s, projLinked, ProjectWorkClaimOptions{
		MaxConcurrent:     2,
		ProjectLimits:     map[string]int{projMain: 2, projLinked: 2, projOther: 1},
		ProjectRepoDirs:   map[string]string{projMain: sharedCommon, projLinked: altCommon, projOther: otherCommon},
		WorkspaceRepoDirs: map[string]string{rootMain: sharedCommon, rootLinked: altCommon, rootOther: otherCommon},
	}, rLinked2, domain.Coordinator)

	foreignClaimID := "foreign-claim-" + uuid.NewV4().String()
	s.recordClaimRepo(foreignClaimID, base+"/foreign.git")
	moveStoreProjectRoot(t, s, projLinked, rootNewLinked)

	projects, bindingsList, repoWork, digestWithClaims, err := s.LoadWaveEvaluationContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assertWaveWorkNoClaimIDLeak(t, repoWork, a1.Claim, a2.Claim, foreignClaimID)
	if got := s.snapshotClaimRepos()[foreignClaimID]; got != base+"/foreign.git" {
		t.Fatalf("wave read pruned foreign claim pin: got %q", got)
	}
	assertWaveWorkHasPinnedActive(t, repoWork, projLinked, sharedCommon)
	assertWaveWorkHasPinnedActive(t, repoWork, projLinked, altCommon)

	bindingsByID := make(map[string]domain.ProjectACPBinding, len(bindingsList))
	for _, b := range bindingsList {
		bindingsByID[b.ProjectID] = b
	}
	gotMainLimit := ComputeSharedRepoLimit(SharedRepoLimitInput{
		ProjectID:      projMain,
		ProjectLimit:   2,
		CandRepoDir:    sharedCommon,
		CandWorkspace:  rootMain,
		Projects:       projects,
		Bindings:       bindingsByID,
		ProjectLimits:  map[string]int{projMain: 2, projLinked: 1, projOther: 1},
		RepoWork:       repoWork,
		LiveRepoByPath: map[string]string{rootMain: sharedCommon, rootLinked: newLinkedCommon, rootNewLinked: newLinkedCommon, rootOther: otherCommon},
	})
	if gotMainLimit != 1 {
		t.Fatalf("expected active in-memory claim pin to clamp projMain to 1 after root swap, got %d", gotMainLimit)
	}

	durableCommon := base + "/durable-wins.git"
	if _, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID: rLinked1, ProjectRoot: rootLinked, RepoCommonDir: durableCommon,
		BaseRevision: strings.Repeat("a", 40), Branch: RequestWorkspaceBranchPrefix + rLinked1,
		WorktreePath: base + "/wt-" + rLinked1,
	}); err != nil {
		t.Fatal(err)
	}
	workAfterDurable, err := s.ListWaveRepoWork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	assertWaveWorkHasPinnedActive(t, workAfterDurable, projLinked, durableCommon)
	for _, w := range workAfterDurable {
		if w.ProjectID == projLinked && w.Active && w.PinnedRepoDir == sharedCommon {
			t.Fatalf("in-memory claim pin overrode durable workspace pin: %+v", workAfterDurable)
		}
	}

	if err := s.ReleaseACPSetup(t.Context(), a1, "", ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseACPSetup(t.Context(), a2, "", ACPTurnStart{}); err != nil {
		t.Fatal(err)
	}
	closeStoreCoordRequest(t, s, rLinked1)
	closeStoreCoordRequest(t, s, rLinked2)
	_, _, _, digestAfterRelease, err := s.LoadWaveEvaluationContext(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if digestAfterRelease == digestWithClaims {
		t.Fatal("expected RepoStateDigest to change when active claim pins change")
	}
	assertDecideWaveRejectsLateClaimPin(t, s, projMain, projLinked, projOther, rootMain, rootNewLinked, rootOther, sharedCommon, otherCommon, digestAfterRelease)
}

func closeStoreCoordRequest(t *testing.T, s *Store, reqID string) {
	t.Helper()
	rev := strings.Repeat("c", 40)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "start"}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatal(err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "add-card"}, uuid.NewV4().String(), RequestInput{Title: "card"})
	if err != nil {
		t.Fatal(err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		actor string
		in    RequestInput
	}{
		{card.ID, RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: rev}},
		{domain.Coordinator, RequestInput{State: "done", ExpectedVersion: 3, Reason: "ok"}},
	} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: step.actor, CardID: card.ID, Action: "move"}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{RequestID: reqID, Actor: domain.Coordinator, Action: "close"}, uuid.NewV4().String(), RequestInput{
		Revision: rev, Verification: "ok", Summary: "done", CardVersions: []string{card.ID + "@4"},
	}); err != nil {
		t.Fatal(err)
	}
}

func buildAmpersandEnrichedWaveVersion(ver, projectCount int, desc string) domain.WaveVersion {
	projects := make([]domain.WaveProjectSpec, 0, projectCount)
	for i := range projectCount {
		key := fmt.Sprintf("P%02d", i+1)
		p := domain.WaveProjectSpec{
			Key:                   key,
			Kind:                  domain.WaveProjectExisting,
			ProjectID:             uuid.NewV4().String(),
			Name:                  "Project " + key,
			Description:           desc,
			RootPath:              "/tmp/amp-" + key,
			RepoCommonDir:         "/tmp/amp-" + key + "/.git",
			ObjectFormat:          "sha1",
			ObservedHead:          strings.Repeat("a", 40),
			ReviewMode:            domain.ReviewModeCoordinator,
			BindingSource:         "durable",
			MaxConcurrentRequests: 1,
			SharedRepoGroupLimit:  1,
			Profiles: domain.WaveProfileSet{
				Coordinator: &domain.ProfileRef{Name: "coord", Version: strings.Repeat("1", 64)},
				Developer:   &domain.ProfileRef{Name: "dev", Version: strings.Repeat("2", 64)},
			},
			DeliveryScope: domain.RuntimeDeliveryScopeLocal,
			Status:        domain.WavePreviewReady,
			Blockers:      []domain.WaveBlocker{},
		}
		p.ConditionDigest = domain.ComputeWaveProjectConditionDigest(p)
		projects = append(projects, p)
	}
	item := domain.WaveWorkItem{
		Key:                  "P01-1",
		ProjectKey:           "P01",
		Goal:                 fmt.Sprintf("Ampersand wave v%d goal", ver),
		ExpectedBaseRevision: projects[0].ObservedHead,
		DependsOn:            []string{},
		MergeConditions:      []domain.WaveMergeCondition{},
		Permissions:          domain.WavePermissionSummary{DeliveryScope: domain.RuntimeDeliveryScopeLocal},
		Limits:               domain.WaveLimitSummary{ProjectMaxConcurrent: 1, SharedRepoMaxConcurrent: 1, RepoCommonDir: projects[0].RepoCommonDir},
		Status:               domain.WavePreviewReady,
		Blockers:             []domain.WaveBlocker{},
		ReapprovalState:      domain.WaveReapprovalNew,
	}
	item.ConditionDigest = domain.ComputeWaveItemConditionDigest(item, projects[0].ConditionDigest)
	v := domain.WaveVersion{
		Title:         fmt.Sprintf("Ampersand Wave v%d", ver),
		Projects:      projects,
		Items:         []domain.WaveWorkItem{item},
		ReadyProjects: projectCount,
		ReadyItems:    1,
		NewItems:      1,
		CreatedBy:     domain.RequestOwner,
	}
	v.Digest = domain.ComputeWaveVersionDigest(v)
	return v
}

func seedAmpersandWave3Versions(t *testing.T, s *Store, projectCount int) (waveID, v3Digest string) {
	t.Helper()
	desc := strings.Repeat("&", 16*1024)
	v1 := buildAmpersandEnrichedWaveVersion(1, projectCount, desc)
	res, err := s.CreateWave(t.Context(), domain.RequestOwner, Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves", Hash: "amp-v1",
	}, v1)
	if err != nil {
		t.Fatalf("CreateWave ampersand v1 failed: %v", err)
	}
	var created domain.WaveCreateReceipt
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}
	waveID = created.Wave.ID
	lastDigest := created.Version.Digest
	for ver := 2; ver <= 3; ver++ {
		if _, err := s.DecideWave(t.Context(), domain.RequestOwner, waveID, Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/decisions", Hash: fmt.Sprintf("amp-dec-%d", ver-1),
		}, DecideWaveInput{
			ExpectedVersion: int64(ver - 1),
			ExpectedDigest:  lastDigest,
			Decision:        domain.WaveDecisionRejected,
		}); err != nil {
			t.Fatalf("DecideWave ampersand v%d failed: %v", ver-1, err)
		}
		nextVer := buildAmpersandEnrichedWaveVersion(ver, projectCount, desc)
		vRes, err := s.AppendWaveVersion(t.Context(), domain.RequestOwner, waveID, Mutation{
			Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/waves/" + waveID + "/versions", Hash: fmt.Sprintf("amp-v%d", ver),
		}, int64(ver-1), 0, nextVer)
		if err != nil {
			t.Fatalf("AppendWaveVersion ampersand v%d failed: %v", ver, err)
		}
		var saved domain.WaveVersion
		if err := json.Unmarshal(vRes.Body, &saved); err != nil {
			t.Fatal(err)
		}
		lastDigest = saved.Digest
	}
	return waveID, lastDigest
}

func assertAmpersandWaveFullCursorWalk(t *testing.T, s *Store, waveID string) {
	t.Helper()
	seenV := map[int64]bool{}
	var vAfter int64
	for {
		page, err := s.GetWaveViewPage(t.Context(), waveID, WaveViewQuery{
			VersionsAfter: vAfter, VersionsLimit: 10, HasVersionsLimit: true,
			DecisionsLimit: 0, HasDecisionsLimit: true,
			EventsLimit: 0, HasEventsLimit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Versions) != 1 || page.CurrentVersion.Version != 3 {
			t.Fatalf("expected 1 version per byte-bounded page with current v3, got len=%d cur=v%d", len(page.Versions), page.CurrentVersion.Version)
		}
		v := page.Versions[0].Version
		if seenV[v] {
			t.Fatalf("duplicate version v%d", v)
		}
		seenV[v] = true
		if !page.HasMoreVersions {
			break
		}
		vAfter = page.NextVersionsAfter
	}
	if len(seenV) != 3 {
		t.Fatalf("expected all 3 versions, got %d", len(seenV))
	}

	seenD := map[int64]bool{}
	var dAfter int64
	for {
		page, err := s.GetWaveViewPage(t.Context(), waveID, WaveViewQuery{
			VersionsLimit: 0, HasVersionsLimit: true,
			DecisionsAfter: dAfter, DecisionsLimit: 10, HasDecisionsLimit: true,
			EventsLimit: 0, HasEventsLimit: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Decisions) != 1 {
			t.Fatalf("expected 1 decision per byte-bounded page, got len=%d", len(page.Decisions))
		}
		dv := page.Decisions[0].WaveVersion
		if seenD[dv] {
			t.Fatalf("duplicate decision v%d", dv)
		}
		seenD[dv] = true
		if !page.HasMoreDecisions {
			break
		}
		dAfter = page.NextDecisionsAfter
	}
	if len(seenD) != 2 {
		t.Fatalf("expected all 2 decisions, got %d", len(seenD))
	}
}

func assertAmpersandWaveDefaultAndZeroPages(t *testing.T, s *Store, waveID, v3Digest string) {
	t.Helper()
	// Default view accounts for current_version size: packs at most 1 version and 1 decision,
	// while events still batch cleanly via waveViewEventsFloorBudget.
	view, err := s.GetWaveView(t.Context(), waveID)
	if err != nil {
		t.Fatal(err)
	}
	if view.CurrentVersion.Version != 3 || view.CurrentVersion.Digest != v3Digest {
		t.Fatalf("unexpected current_version: v%d digest=%s", view.CurrentVersion.Version, view.CurrentVersion.Digest)
	}
	if len(view.Versions) != 1 || !view.HasMoreVersions || view.NextVersionsAfter != 1 {
		t.Fatalf("expected 1 packed version when current_version exceeds 2 MiB budget, got len=%d more=%v next=%d",
			len(view.Versions), view.HasMoreVersions, view.NextVersionsAfter)
	}
	if len(view.Decisions) != 1 || !view.HasMoreDecisions || view.NextDecisionsAfter != 1 {
		t.Fatalf("expected 1 packed decision when budget exhausted, got len=%d more=%v next=%d",
			len(view.Decisions), view.HasMoreDecisions, view.NextDecisionsAfter)
	}
	if len(view.Events) != 5 || view.HasMoreEvents {
		t.Fatalf("expected all 5 tiny events via floor budget, got len=%d more=%v", len(view.Events), view.HasMoreEvents)
	}
	encoded, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 4*1024*1024 || len(encoded) >= 8*1024*1024 {
		t.Fatalf("expected 22-project ampersand default view between 4 MiB and 8 MiB, got %d bytes", len(encoded))
	}
}

func assertAmpersandWaveZeroLimitPage(t *testing.T, s *Store, waveID string) {
	t.Helper()
	// Zero-limit query still returns authoritative current_version without loading history slices.
	curOnly, err := s.GetWaveViewPage(t.Context(), waveID, WaveViewQuery{
		VersionsLimit: 0, HasVersionsLimit: true,
		DecisionsLimit: 0, HasDecisionsLimit: true,
		EventsLimit: 0, HasEventsLimit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if curOnly.CurrentVersion.Version != 3 || len(curOnly.Versions) != 0 || len(curOnly.Decisions) != 0 || len(curOnly.Events) != 0 {
		t.Fatalf("limit=0 returned unexpected slices: v=%d d=%d e=%d", len(curOnly.Versions), len(curOnly.Decisions), len(curOnly.Events))
	}
	if !curOnly.HasMoreVersions || !curOnly.HasMoreDecisions || !curOnly.HasMoreEvents {
		t.Fatalf("limit=0 must report has_more=true: v=%v d=%v e=%v", curOnly.HasMoreVersions, curOnly.HasMoreDecisions, curOnly.HasMoreEvents)
	}
}

func TestGetWaveViewPageAccountsForCurrentVersionInHistoryBudget(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	// 22 projects x 16 KiB '&' descriptions -> ~2.16 MiB per WaveVersion after JSON HTML escaping,
	// exceeding WaveViewPageByteBudget (2 MiB) in current_version alone.
	waveID, v3Digest := seedAmpersandWave3Versions(t, s, 22)
	assertAmpersandWaveDefaultAndZeroPages(t, s, waveID, v3Digest)
	assertAmpersandWaveZeroLimitPage(t, s, waveID)
	assertAmpersandWaveFullCursorWalk(t, s, waveID)
}
