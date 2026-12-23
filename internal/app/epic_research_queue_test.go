package app_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

type researchQueueFixture struct {
	t          *testing.T
	f          *fixture
	project    domain.Project
	baseSHA    string
	commonDir  string
	tokenFile  string
	ownerToken string
	coordHome  string
	devHome    string
	cfg        acp.Config
}

func newResearchQueueFixture(t *testing.T, turnTimeoutSeconds int) *researchQueueFixture {
	t.Helper()
	f, p, baseSHA := setupGitACPFixture(t)
	ownerToken := uuid.NewV4().String()
	tokenDir := filepath.Join(t.TempDir(), "private")
	if err := os.Mkdir(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(tokenDir, "owner.token")
	if err := local.WritePrivateFile(tokenFile, []byte(ownerToken+"\n"), false); err != nil {
		t.Fatal(err)
	}
	coordHome := t.TempDir()
	devHome := t.TempDir()
	commonDir := filepath.Join(p.RootPath, ".git")
	if turnTimeoutSeconds <= 0 {
		turnTimeoutSeconds = 30
	}
	trueBin, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	cfg := acp.Config{
		Artelctl:           trueBin,
		TurnTimeoutSeconds: turnTimeoutSeconds,
		Projects: map[string]acp.Project{
			p.ID: {
				MaxConcurrentRequests: 2,
				Research:              &acp.ResearchConfig{Mode: acp.ResearchLandlock},
				Coordinator:           acp.Profile{Command: []string{trueBin}, Home: coordHome, Model: "coord-model"},
				Developer:             acp.Profile{Command: []string{trueBin}, Home: devHome, Model: "dev-model"},
			},
		},
	}
	return &researchQueueFixture{
		t:          t,
		f:          f,
		project:    p,
		baseSHA:    baseSHA,
		commonDir:  commonDir,
		tokenFile:  tokenFile,
		ownerToken: ownerToken,
		coordHome:  coordHome,
		devHome:    devHome,
		cfg:        cfg,
	}
}

func (rq *researchQueueFixture) createBrief(brief string) domain.EpicGoal {
	rq.t.Helper()
	res, err := rq.f.s.RequestEpicGoal(rq.t.Context(), domain.RequestOwner, uuid.NewV4().String(), store.RequestEpicGoalInput{
		ProjectID: rq.project.ID,
		Brief:     brief,
	})
	if err != nil {
		rq.t.Fatal(err)
	}
	var goal domain.EpicGoal
	if err := json.Unmarshal(res.Body, &goal); err != nil {
		rq.t.Fatal(err)
	}
	return goal
}

func (rq *researchQueueFixture) enqueueResearch(goalID string, expectedVersion int64) domain.EpicResearchAttempt {
	rq.t.Helper()
	paths := local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile}
	readiness := app.NewProjectReadiness(rq.f.s, paths, "", true, rq.cfg)
	binding, err := readiness.ResearchBinding(rq.project.ID, rq.project.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: rq.commonDir, WorktreesRoot: ""})
	if err != nil {
		rq.t.Fatal(err)
	}
	res, err := rq.f.s.EnqueueEpicResearch(rq.t.Context(), domain.RequestOwner, goalID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID:       rq.project.ID,
		ExpectedVersion: expectedVersion,
		ProjectRoot:     rq.project.RootPath,
		RepoCommonDir:   rq.commonDir,
		BaseSHA:         rq.baseSHA,
		Binding:         binding,
	})
	if err != nil {
		rq.t.Fatal(err)
	}
	var att domain.EpicResearchAttempt
	if err := json.Unmarshal(res.Body, &att); err != nil {
		rq.t.Fatal(err)
	}
	return att
}

func (rq *researchQueueFixture) startWorkers() (stop func() error) {
	rq.t.Helper()
	ctx, cancel := context.WithCancel(rq.t.Context())
	workers := app.ACPWorkers{
		Config:     rq.cfg,
		Database:   rq.f.s,
		Paths:      local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile},
		OwnerToken: rq.ownerToken,
		Endpoint:   "http://127.0.0.1:1",
	}
	done := make(chan error, 1)
	go func() { done <- workers.Run(ctx) }()
	var once sync.Once
	var runErr error
	stop = func() error {
		once.Do(func() {
			cancel()
			runErr = <-done
		})
		return runErr
	}
	rq.t.Cleanup(func() { _ = stop() })
	return stop
}

func TestEpicResearchQueuePolicyChangesBeforeLaunch(t *testing.T) {
	for _, change := range []string{"mode", "profile", "policy-file"} {
		t.Run(change, func(t *testing.T) {
			rq := newResearchQueueFixture(t, 30)
			project := rq.cfg.Projects[rq.project.ID]
			native := newNativeResearchFixture(t, "unused")
			if change == "policy-file" {
				project.Research = native
			}
			rq.cfg.Projects[rq.project.ID] = project
			goal := rq.createBrief("Pin policy at enqueue")
			queued := rq.enqueueResearch(goal.ID, 0)
			switch change {
			case "mode":
				project.Research = native
			case "profile":
				project.Coordinator.Model = "different-model"
			case "policy-file":
				if err := local.WritePrivateFile(native.PolicyFile, []byte("changed synthetic policy"), true); err != nil {
					t.Fatal(err)
				}
			}
			rq.cfg.Projects[rq.project.ID] = project
			var launches atomic.Int32
			t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
				launches.Add(1)
				return acp.ResearchTurnResult{}, nil
			}))
			stop := rq.startWorkers()
			view := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if view.Research.AttemptID != queued.AttemptID || view.Research.ReasonCode != "research_policy_changed" ||
				view.Goal.CurrentVersion != 0 || launches.Load() != 0 {
				t.Fatalf("changed policy reached the adapter: %+v, launches=%d", view.Research, launches.Load())
			}
		})
	}
}

func TestEpicResearchQueueV30PolicyAndProtectedRoot(t *testing.T) {
	for _, mode := range []acp.ResearchMode{acp.ResearchLandlock, acp.ResearchNative} {
		for _, overlap := range []bool{false, true} {
			name := string(mode)
			if overlap {
				name += "-owner-path-overlap"
			}
			t.Run(name, func(t *testing.T) {
				rq := newResearchQueueFixture(t, 10)
				if mode == acp.ResearchNative {
					project := rq.cfg.Projects[rq.project.ID]
					project.Research = newNativeResearchFixture(t, "unused")
					rq.cfg.Projects[rq.project.ID] = project
				}
				goal := rq.createBrief("Check a migrated research attempt")
				attempt := rq.enqueueResearch(goal.ID, 0)
				eraseResearchBinding(t, rq.f.path, attempt.AttemptID)
				if overlap {
					// The token destination changed after the attempt was queued.
					rq.tokenFile = filepath.Join(rq.project.RootPath, "synthetic-owner.token")
				}
				assertLegacyResearchLaunch(t, rq, goal.ID, mode, overlap)
			})
		}
	}
}

func eraseResearchBinding(t *testing.T, path, attemptID string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	// Match the empty fields that migration from v30 assigns to an existing row.
	if _, err := db.ExecContext(t.Context(), `
		UPDATE epic_research_attempts SET profile_fingerprint='', research_mode='' WHERE operation_id=?`,
		attemptID); err != nil {
		t.Fatal(err)
	}
}

func assertLegacyResearchLaunch(t *testing.T, rq *researchQueueFixture, goalID string, mode acp.ResearchMode, overlap bool) {
	t.Helper()
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	var launches atomic.Int32
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		launches.Add(1)
		if err := turn.BeforePrompt("v30-test", acp.SessionInfo{}); err != nil {
			return acp.ResearchTurnResult{}, err
		}
		return acp.ResearchTurnResult{Output: validProposalJSON("Inspect fixture", "test")}, nil
	}))
	stop := rq.startWorkers()
	state := domain.EpicResearchFailed
	reason := "research_policy_changed"
	var launchCount int32
	if overlap {
		reason = "project_path_unsafe"
	} else if mode == acp.ResearchLandlock {
		state = domain.EpicResearchProposed
		reason = ""
		launchCount = 1
	}
	view := rq.waitResearchState(goalID, state)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if view.Research.ReasonCode != reason || launches.Load() != launchCount {
		t.Fatalf("unexpected v30 outcome: %+v, launches=%d", view.Research, launches.Load())
	}
}

func newNativeResearchFixture(t *testing.T, mode string) *acp.ResearchConfig {
	t.Helper()
	home := filepath.Join(t.TempDir(), "home")
	if err := local.EnsurePrivateDir(home); err != nil {
		t.Fatal(err)
	}
	policy := filepath.Join(home, "policy.toml")
	if err := local.WritePrivateFile(policy, []byte("synthetic research policy"), false); err != nil {
		t.Fatal(err)
	}
	return &acp.ResearchConfig{
		TrustedAdapter: true,
		Profile:        &acp.Profile{Command: []string{"/usr/bin/python3", mode}, Home: home, Model: "gpt-6.2-astra"},
		SandboxOption:  &acp.Option{ID: "mode", Value: "native-safe"},
		PolicyFile:     policy,
	}
}

func TestEpicResearchNativePreflightProtectedPaths(t *testing.T) {
	for _, name := range []string{"shared-review-binary", "protected-home", "linked-policy", "non-executable"} {
		t.Run(name, func(t *testing.T) {
			rq := newResearchQueueFixture(t, 10)
			project := rq.cfg.Projects[rq.project.ID]
			profile := newNativeResearchFixture(t, "unused")
			project.Research = profile
			project.Review = &acp.ReviewConfig{AgyBin: profile.Profile.Command[0]}
			wantError := name != "shared-review-binary"
			switch name {
			case "protected-home":
				project.Review.AgyBin = filepath.Join(profile.Profile.Home, "review-adapter")
			case "linked-policy":
				// A second reference to a temporary dummy file must not be read as policy.
				source := filepath.Join(profile.Profile.Home, "dummy-private-file")
				if err := os.Link(profile.PolicyFile, source); err != nil {
					t.Fatal(err)
				}
				if _, err := local.ReadPrivateFile(source); err != nil {
					t.Fatalf("ordinary private reader changed behavior: %v", err)
				}
			case "non-executable":
				path := filepath.Join(t.TempDir(), "fixture")
				perm := os.FileMode(0o600)
				if os.Geteuid() != 0 {
					// The owner cannot execute this file even though an execute bit is set.
					perm = 0o601
				}
				// #nosec G306,G703 -- Synthetic permissions fixture owned by the test.
				if err := os.WriteFile(path, []byte("fixture"), perm); err != nil {
					t.Fatal(err)
				}
				profile.Profile.Command[0] = path
			}
			rq.cfg.Projects[rq.project.ID] = project
			paths := local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile}
			readiness := app.NewProjectReadiness(rq.f.s, paths, "", true, rq.cfg)
			binding, err := readiness.ResearchBinding(rq.project.ID, rq.project.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: rq.commonDir, WorktreesRoot: ""})
			if (err != nil) != wantError || (!wantError && binding.Mode != string(acp.ResearchNative)) {
				t.Fatalf("unexpected preflight result: %v, %v", binding, err)
			}
		})
	}
}

func TestEpicResearchQueueLiveNativeAdapter(t *testing.T) {
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return acp.ErrIsolationUnavailable }))
	for _, tt := range []struct {
		mode    string
		reason  string
		prompts int
	}{
		{mode: "native-ok", prompts: 1},
		{mode: "native-reset-at-gate", reason: "research_policy_lost"},
		{mode: "native-reset-after-prompt", reason: "research_policy_lost", prompts: 1},
		{mode: "native-legacy-reset-at-gate", reason: "research_policy_lost"},
		{mode: "native-legacy-reset-after-prompt", reason: "research_policy_lost", prompts: 1},
		{mode: "native-legacy-unchanged", prompts: 1},
		{mode: "native-legacy-ambiguous", reason: "research_policy_lost", prompts: 1},
		{mode: "native-legacy-ambiguous-setup", reason: "research_policy_unconfirmed"},
		{mode: "native-legacy-transfer-at-gate", reason: "research_policy_lost"},
		{mode: "native-legacy-transfer-after-prompt", reason: "research_policy_lost", prompts: 1},
		{mode: "native-legacy-transfer-on-setup", reason: "research_policy_unconfirmed"},
		{mode: "native-legacy-no-mode", prompts: 1},
		{mode: "native-split-stable", prompts: 1},
		{mode: "native-split-configured", prompts: 1},
		{mode: "native-split-configured-reset", reason: "research_policy_lost"},
		{mode: "native-split-reset-on-setup", reason: "research_policy_unconfirmed"},
		{mode: "native-split-reset-at-gate", reason: "research_policy_lost"},
		{mode: "native-split-reset-after-prompt", reason: "research_policy_lost", prompts: 1},
		{mode: "native-split-legacy-reset", reason: "research_policy_lost", prompts: 1},
		{mode: "native-policy-changed", reason: "research_policy_changed"},
		{mode: "native-config-timeout", reason: "research_timeout"},
		{mode: "native-unconfirmed", reason: "research_policy_unconfirmed"},
		{mode: "native-auth-refused", reason: "research_session_refused"},
		{mode: "native-dirty", reason: "research_verification_failed", prompts: 1},
		{mode: "native-cleanup", reason: "research_cleanup_failed", prompts: 1},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			rq := newResearchQueueFixture(t, 10)
			if tt.mode == "native-config-timeout" {
				rq.cfg.TurnTimeoutSeconds = 2
			}
			project := rq.cfg.Projects[rq.project.ID]
			native := newNativeResearchFixture(t, tt.mode)
			if strings.HasPrefix(tt.mode, "native-legacy-") || strings.HasPrefix(tt.mode, "native-split-") {
				native.SandboxOption.ID = "permission"
			}
			if strings.HasPrefix(tt.mode, "native-split-configured") {
				native.Profile.Options = []acp.Option{{ID: "other-mode", Value: "review"}}
			}
			project.Research = native
			rq.cfg.Projects[rq.project.ID] = project
			script, err := filepath.Abs("../acp/testdata/research_agent.py")
			if err != nil {
				t.Fatal(err)
			}
			native.Profile.Command = []string{"/usr/bin/python3", script, tt.mode}
			var gateStopped <-chan struct{}
			if strings.HasSuffix(tt.mode, "-at-gate") {
				gateStopped = holdNativeResearchAfterCommit(t, native)
			}
			if tt.mode == "native-cleanup" {
				t.Cleanup(app.SetBeforeResearchCleanupForTest(func(_, runtimeRoot string) {
					_ = os.RemoveAll(runtimeRoot)
					_ = os.Symlink(native.Profile.Home, runtimeRoot)
				}))
			}
			assertLiveNativeResearch(t, rq, native.Profile.Home, tt.reason, tt.prompts)
			if gateStopped != nil {
				select {
				case <-gateStopped:
				default:
					t.Fatal("adapter survived the reported policy reset while the committed gate was held")
				}
			}
		})
	}
}

func holdNativeResearchAfterCommit(t *testing.T, cfg *acp.ResearchConfig) <-chan struct{} {
	t.Helper()
	dir, err := os.MkdirTemp("", "artel-native-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	addr := &net.UnixAddr{Name: filepath.Join(dir, "gate"), Net: "unix"}
	listener, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cfg.Profile.Command = append(cfg.Profile.Command, addr.Name)
	stopped := make(chan struct{})
	t.Cleanup(app.SetRunResearchACPForTest(func(ctx context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		gate := turn.BeforePrompt
		turn.BeforePrompt = func(sessionID string, info acp.SessionInfo) error {
			if err := gate(sessionID, info); err != nil {
				return err
			}
			deadline := time.Now().Add(5 * time.Second)
			if err := listener.SetDeadline(deadline); err != nil {
				return err
			}
			conn, err := listener.AcceptUnix()
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			if err := conn.SetDeadline(deadline); err != nil {
				return err
			}
			if _, err := conn.Write([]byte("g")); err != nil {
				return err
			}
			// The adapter keeps the socket open until the client observes
			// the reset and stops the adapter, while this gate is still held.
			var b [1]byte
			if _, err := conn.Read(b[:]); !errors.Is(err, io.EOF) {
				return errors.New("adapter did not stop while the committed gate was held")
			}
			close(stopped)
			return nil
		}
		return acp.RunResearch(ctx, turn)
	}))
	return stopped
}

func assertLiveNativeResearch(t *testing.T, rq *researchQueueFixture, home, reason string, prompts int) {
	t.Helper()
	goal := rq.createBrief("Check native policy with synthetic adapter")
	queued := rq.enqueueResearch(goal.ID, 0)
	stop := rq.startWorkers()
	want := domain.EpicResearchFailed
	var version int64
	if reason == "" {
		want = domain.EpicResearchProposed
		version = 1
	}
	view := rq.waitResearchState(goal.ID, want)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if view.Research.AttemptID != queued.AttemptID || view.Research.ReasonCode != reason ||
		view.Goal.CurrentVersion != version {
		t.Fatalf("unexpected native result: %+v", view.Research)
	}
	reopened, err := store.Open(t.Context(), rq.f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if err := reopened.RecoverACP(t.Context()); err != nil {
		t.Fatal(err)
	}
	claim, err := reopened.ClaimProjectWork(t.Context(), rq.project.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 2, IncludeResearch: true})
	if err != nil || claim != nil {
		t.Fatalf("unexpected research retry after recovery: %+v, %v", claim, err)
	}
	recovered, err := reopened.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
	if err != nil || recovered.Research == nil || recovered.Research.AttemptID != queued.AttemptID ||
		recovered.Research.State != want || recovered.Goal.CurrentVersion != version {
		t.Fatalf("native outcome changed across restart: %+v", recovered.Research)
	}
	// #nosec G304 -- Synthetic log in this test's private HOME.
	log, err := os.ReadFile(filepath.Join(home, "prompts"))
	if prompts == 0 && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected prompt before admission: %q, %v", log, err)
	}
	if prompts == 1 && (err != nil || string(log) != "prompt\n") {
		t.Fatalf("expected one prompt, got %q, %v", log, err)
	}
}

func (rq *researchQueueFixture) waitSignalOrFail(ch <-chan struct{}, stop func() error, goalID string) {
	rq.t.Helper()
	select {
	case <-ch:
	case <-time.After(15 * time.Second):
		stopErr := stop()
		vTimeout, readErr := rq.f.s.ReadEpicGoal(rq.t.Context(), rq.project.ID, goalID)
		rq.t.Fatalf("timed out waiting for research prompt start (workerErr=%v readErr=%v research=%+v)", stopErr, readErr, vTimeout.Research)
	}
}

func (rq *researchQueueFixture) waitResearchState(goalID string, want domain.EpicResearchState) domain.EpicGoalView {
	rq.t.Helper()
	var view domain.EpicGoalView
	acpEventually(rq.t, func() bool {
		v, err := rq.f.s.ReadEpicGoal(rq.t.Context(), rq.project.ID, goalID)
		if err != nil || v.Research == nil || v.Research.State != want {
			return false
		}
		view = v
		return true
	})
	return view
}

func validProposalJSON(goalText, checkA string) string {
	payload := map[string]any{
		"goal":       goalText,
		"boundaries": []string{"Local repository only; no remote push."},
		"criteria": []map[string]any{
			{"id": "auth-revoke", "description": "Revoke active tokens", "check": checkA, "required": true},
			{"id": "audit-entry", "description": "Record audit event", "check": "Audit test verifies log row", "required": true},
		},
		"delivery_scope": []map[string]any{
			{"key": "token-revoke", "title": "Revoke tokens", "summary": "Invalidate active session", "criteria_ids": []string{"auth-revoke"}},
			{"key": "audit-log", "title": "Add audit log", "summary": "Write audit record", "criteria_ids": []string{"audit-entry"}, "depends_on": []string{"token-revoke"}},
		},
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func sampleManualProposal(projectID string, expectedVersion int64, goalText string) store.ReviseEpicGoalVersionInput {
	return store.ReviseEpicGoalVersionInput{
		ProjectID:       projectID,
		ExpectedVersion: expectedVersion,
		Goal:            goalText,
		Boundaries:      []string{"Manual boundary"},
		Criteria: []domain.EpicGoalCriterion{
			{ID: "manual-crit", Description: "Manual criterion", Check: "Manual test passes", Required: true},
		},
		DeliveryScope: []domain.EpicGoalDeliveryItem{
			{Key: "manual-item", Title: "Manual work", CriteriaIDs: []string{"manual-crit"}},
		},
	}
}

func assertResearchPromptAndDeniedPaths(t *testing.T, rq *researchQueueFixture, prompts []string, deniedSnapshots [][]string) {
	t.Helper()
	if len(prompts) != 2 {
		t.Fatalf("expected 2 research prompts, got %d", len(prompts))
	}
	for i, p := range prompts {
		if !strings.Contains(p, "Revoke active user sessions on password reset") {
			t.Fatalf("prompt %d missing brief: %s", i+1, p)
		}
		if strings.Contains(p, rq.ownerToken) || strings.Contains(p, rq.tokenFile) {
			t.Fatalf("prompt %d leaked owner token or token path", i+1)
		}
	}
	if !strings.Contains(prompts[1], "Revoke live sessions v1") || !strings.Contains(prompts[1], "Check already-open sessions immediately") {
		t.Fatalf("v2 prompt missing prior version or owner comment: %s", prompts[1])
	}
	joinedDenied := strings.Join(deniedSnapshots[0], "\n")
	for _, mustDeny := range []string{rq.tokenFile, rq.coordHome, rq.devHome} {
		if !strings.Contains(joinedDenied, mustDeny) {
			t.Fatalf("expected %s in DeniedPaths, got %v", mustDeny, deniedSnapshots[0])
		}
	}
}

func assertProposedEpicVersion(t *testing.T, v domain.EpicGoalView, wantVersion int64, wantTurnID, wantSHA string, wantAffected int) {
	t.Helper()
	if v.Goal.CurrentVersion != wantVersion || int64(len(v.Versions)) != wantVersion ||
		v.Research == nil || v.Research.AttemptID != wantTurnID || v.Research.ProducedVersion != wantVersion {
		t.Fatalf("unexpected v%d research summary: %+v", wantVersion, v)
	}
	ver := v.Versions[wantVersion-1]
	if ver.CreatedBy != domain.Coordinator || ver.ResearchTurnID != wantTurnID || ver.ResearchBaseSHA != wantSHA || len(v.Requests) != 0 {
		t.Fatalf("unexpected v%d proposal version: %+v requests=%d", wantVersion, ver, len(v.Requests))
	}
	if wantAffected > 0 && (ver.Diff == nil || len(ver.Diff.AffectedItems) != wantAffected) {
		t.Fatalf("expected %d affected items in v%d diff, got %+v", wantAffected, wantVersion, ver.Diff)
	}
}

// TestEpicResearchQueueV1AndRevisionV2WithPromptBoundaries verifies end-to-end
// v1 proposal creation and v2 revision after changes_requested through
// ACPWorkers, checking prompt contents, secret/path isolation, and no premature
// implementation requests.
func TestEpicResearchQueueV1AndRevisionV2WithPromptBoundaries(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

	var mu sync.Mutex
	var prompts []string
	var deniedSnapshots [][]string
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-1", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		mu.Lock()
		call := len(prompts) + 1
		prompts = append(prompts, turn.Prompt)
		deniedSnapshots = append(deniedSnapshots, append([]string(nil), turn.DeniedPaths...))
		mu.Unlock()
		if call == 1 {
			return acp.ResearchTurnResult{Output: validProposalJSON("Revoke live sessions v1", "Session denied after revoke")}, nil
		}
		return acp.ResearchTurnResult{Output: validProposalJSON("Revoke live sessions v2", "Existing open session denied immediately")}, nil
	}))

	goal := rq.createBrief("Revoke active user sessions on password reset")
	att1 := rq.enqueueResearch(goal.ID, 0)
	stop := rq.startWorkers()

	v1 := rq.waitResearchState(goal.ID, domain.EpicResearchProposed)
	assertProposedEpicVersion(t, v1, 1, att1.AttemptID, rq.baseSHA, 0)

	if _, err := rq.f.s.DecideEpicGoal(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.DecideEpicGoalInput{
		ProjectID:       rq.project.ID,
		ExpectedVersion: 1,
		Decision:        domain.EpicGoalDecisionChangesRequested,
		Comment:         "Check already-open sessions immediately",
	}); err != nil {
		t.Fatal(err)
	}
	att2 := rq.enqueueResearch(goal.ID, 1)

	var v2 domain.EpicGoalView
	acpEventually(t, func() bool {
		v, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
		if err != nil || v.Goal.CurrentVersion != 2 || v.Research == nil || v.Research.State != domain.EpicResearchProposed {
			return false
		}
		v2 = v
		return true
	})
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertProposedEpicVersion(t, v2, 2, att2.AttemptID, rq.baseSHA, 2)
	mu.Lock()
	defer mu.Unlock()
	assertResearchPromptAndDeniedPaths(t, rq, prompts, deniedSnapshots)
}

// TestEpicResearchQueueStopBeforeAndAfterCommitNoDuplicatePrompt verifies that
// stopping the worker before commit leaves running for RecoverACP -> unknown
// without re-prompting, and stopping after commit allows reading the recorded
// proposal after restart without re-prompting or needing the lost model text.
func TestEpicResearchQueueStopBeforeAndAfterCommitNoDuplicatePrompt(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

	// Case A: stop daemon while running BEFORE proposal commit -> RecoverACP marks unknown, restart never re-prompts.
	var beforeCommitCalls atomic.Int32
	enteredRunning := make(chan struct{})
	t.Cleanup(app.SetRunResearchACPForTest(func(runCtx context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-stop", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		beforeCommitCalls.Add(1)
		close(enteredRunning)
		<-runCtx.Done()
		return acp.ResearchTurnResult{}, runCtx.Err()
	}))

	goalA := rq.createBrief("Stop before commit")
	rq.enqueueResearch(goalA.ID, 0)
	stop1 := rq.startWorkers()
	rq.waitSignalOrFail(enteredRunning, stop1, goalA.ID)
	if err := stop1(); err != nil {
		t.Fatal(err)
	}
	vMid, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goalA.ID)
	if err != nil || vMid.Research == nil || vMid.Research.State != domain.EpicResearchRunning {
		t.Fatalf("expected durable running state on shutdown before commit, got %+v err=%v", vMid.Research, err)
	}
	// Restart recovers running -> unknown without re-prompting.
	stop2 := rq.startWorkers()
	vUnknown := rq.waitResearchState(goalA.ID, domain.EpicResearchUnknown)
	time.Sleep(150 * time.Millisecond)
	if err := stop2(); err != nil {
		t.Fatal(err)
	}
	if beforeCommitCalls.Load() != 1 || vUnknown.Goal.CurrentVersion != 0 {
		t.Fatalf("unexpected re-prompt or version after stop before commit: calls=%d view=%+v", beforeCommitCalls.Load(), vUnknown)
	}

	// Case B: stop daemon AFTER commit -> restart reads recorded version without re-prompting or needing lost output.
	var afterCommitCalls atomic.Int32
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-ok", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		afterCommitCalls.Add(1)
		return acp.ResearchTurnResult{Output: validProposalJSON("Committed before restart", "Verified check")}, nil
	}))
	goalB := rq.createBrief("Stop after commit")
	rq.enqueueResearch(goalB.ID, 0)
	stop3 := rq.startWorkers()
	rq.waitResearchState(goalB.ID, domain.EpicResearchProposed)
	if err := stop3(); err != nil {
		t.Fatal(err)
	}
	// Restart with a failing runner to prove the already-committed proposal is read without re-running the model.
	t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		afterCommitCalls.Add(1)
		return acp.ResearchTurnResult{}, errors.New("model output unavailable after restart")
	}))
	stop4 := rq.startWorkers()
	time.Sleep(150 * time.Millisecond)
	if err := stop4(); err != nil {
		t.Fatal(err)
	}
	vAfter, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goalB.ID)
	if err != nil || vAfter.Goal.CurrentVersion != 1 || vAfter.Research == nil || vAfter.Research.State != domain.EpicResearchProposed || afterCommitCalls.Load() != 1 {
		t.Fatalf("expected committed proposal preserved without re-prompt: calls=%d view=%+v err=%v", afterCommitCalls.Load(), vAfter, err)
	}
}

// TestEpicResearchQueueManualProposalCompetitionBeforePromptAndBeforeAccept
// verifies that a manual owner proposal wins both before BeforePrompt (model is
// never prompted) and after BeforePrompt before AcceptEpicResearch (late model
// output becomes superseded without overwriting manual v1).
func TestEpicResearchQueueManualProposalCompetitionBeforePromptAndBeforeAccept(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

	// 1. Manual proposal committed BEFORE BeforePrompt -> model prompt is never sent.
	var promptSentBefore atomic.Int32
	goalBefore := rq.createBrief("Manual wins before prompt")
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if _, err := rq.f.s.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, goalBefore.ID, uuid.NewV4().String(),
			sampleManualProposal(rq.project.ID, 0, "Owner manual v1 before prompt")); err != nil {
			return acp.ResearchTurnResult{}, err
		}
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-stale-pre", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		promptSentBefore.Add(1)
		return acp.ResearchTurnResult{Output: validProposalJSON("Late coordinator proposal", "check")}, nil
	}))
	rq.enqueueResearch(goalBefore.ID, 0)
	stop1 := rq.startWorkers()
	vBefore := rq.waitResearchState(goalBefore.ID, domain.EpicResearchSuperseded)
	if err := stop1(); err != nil {
		t.Fatal(err)
	}
	if promptSentBefore.Load() != 0 || vBefore.Research.ReasonCode != "goal_version_changed" ||
		vBefore.Goal.CurrentVersion != 1 || vBefore.Versions[0].CreatedBy != domain.RequestOwner {
		t.Fatalf("unexpected pre-prompt competition outcome: prompts=%d view=%+v", promptSentBefore.Load(), vBefore)
	}

	// 2. Manual proposal committed AFTER BeforePrompt and BEFORE AcceptEpicResearch -> superseded without overwrite.
	goalAfter := rq.createBrief("Manual wins before save")
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-stale-post", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		if _, err := rq.f.s.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, goalAfter.ID, uuid.NewV4().String(),
			sampleManualProposal(rq.project.ID, 0, "Owner manual v1 during research")); err != nil {
			return acp.ResearchTurnResult{}, err
		}
		return acp.ResearchTurnResult{Output: validProposalJSON("Coordinator v1 that arrived late", "check")}, nil
	}))
	rq.enqueueResearch(goalAfter.ID, 0)
	stop2 := rq.startWorkers()
	vAfter := rq.waitResearchState(goalAfter.ID, domain.EpicResearchSuperseded)
	if err := stop2(); err != nil {
		t.Fatal(err)
	}
	if vAfter.Research.ReasonCode != "goal_version_changed" || vAfter.Goal.CurrentVersion != 1 ||
		len(vAfter.Versions) != 1 || vAfter.Versions[0].CreatedBy != domain.RequestOwner ||
		vAfter.Versions[0].Goal != "Owner manual v1 during research" {
		t.Fatalf("unexpected post-prompt competition outcome: %+v", vAfter)
	}
}

func assertBadProposalRejectedNoLeak(t *testing.T, rq *researchQueueFixture, goalID string, expectedVersion int64, rawOutput, wantReason, secretMarker string) {
	t.Helper()
	restore := app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-bad", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		return acp.ResearchTurnResult{Output: rawOutput}, nil
	})
	defer restore()

	rq.enqueueResearch(goalID, expectedVersion)
	stop := rq.startWorkers()
	view := rq.waitResearchState(goalID, domain.EpicResearchFailed)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if view.Research.ReasonCode != wantReason || view.Goal.CurrentVersion != expectedVersion {
		t.Fatalf("got reason=%q version=%d want reason=%q version=%d", view.Research.ReasonCode, view.Goal.CurrentVersion, wantReason, expectedVersion)
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), secretMarker) {
		t.Fatalf("raw model output leaked into epic goal view: %s", encoded)
	}
}

// TestEpicResearchQueueRejectsMalformedProposalsAndPreservesIndependentWork
// verifies strict rejection of duplicate/extra/case-aliased fields, trailing
// JSON, dependency cycles, and dropped required criteria without leaking raw
// model output or blocking independent requests.
func TestEpicResearchQueueRejectsMalformedProposalsAndPreservesIndependentWork(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	const canary = "RAW_SECRET_CANARY_98765"

	cases := []struct {
		name       string
		output     string
		wantReason string
	}{
		{
			name:       "duplicate_field",
			output:     `{"goal":"first","goal":"` + canary + `","boundaries":["b"],"criteria":[{"id":"c1","description":"d","check":"ok","required":true}],"delivery_scope":[{"key":"i1","title":"t","criteria_ids":["c1"]}]}`,
			wantReason: "research_proposal_invalid",
		},
		{
			name:       "extra_field",
			output:     `{"goal":"g","project_id":"` + canary + `","boundaries":["b"],"criteria":[{"id":"c1","description":"d","check":"ok","required":true}],"delivery_scope":[{"key":"i1","title":"t","criteria_ids":["c1"]}]}`,
			wantReason: "research_proposal_invalid",
		},
		{
			name:       "case_alias_field",
			output:     `{"Goal":"` + canary + `","boundaries":["b"],"criteria":[{"id":"c1","description":"d","check":"ok","required":true}],"delivery_scope":[{"key":"i1","title":"t","criteria_ids":["c1"]}]}`,
			wantReason: "research_proposal_invalid",
		},
		{
			name:       "trailing_json",
			output:     validProposalJSON("g", "ok") + ` {"extra":"` + canary + `"}`,
			wantReason: "research_proposal_invalid",
		},
		{
			name:       "dependency_cycle",
			output:     `{"goal":"` + canary + `","boundaries":["b"],"criteria":[{"id":"c1","description":"d","check":"ok","required":true}],"delivery_scope":[{"key":"a","title":"A","criteria_ids":["c1"],"depends_on":["b"]},{"key":"b","title":"B","criteria_ids":["c1"],"depends_on":["a"]}]}`,
			wantReason: "research_proposal_rejected",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			goal := rq.createBrief("Reject " + tc.name)
			assertBadProposalRejectedNoLeak(t, rq, goal.ID, 0, tc.output, tc.wantReason, canary)
		})
	}

	// Dropping a required criterion during v2 revision must also be rejected.
	goalDrop := rq.createBrief("Drop required criterion on v2")
	if _, err := rq.f.s.ReviseEpicGoalVersion(t.Context(), domain.RequestOwner, goalDrop.ID, uuid.NewV4().String(),
		sampleManualProposal(rq.project.ID, 0, "Manual v1 with required manual-crit")); err != nil {
		t.Fatal(err)
	}
	if _, err := rq.f.s.DecideEpicGoal(t.Context(), domain.RequestOwner, goalDrop.ID, uuid.NewV4().String(), store.DecideEpicGoalInput{
		ProjectID: rq.project.ID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionChangesRequested, Comment: "Refine",
	}); err != nil {
		t.Fatal(err)
	}
	dropJSON := `{"goal":"` + canary + `","boundaries":["b"],"criteria":[{"id":"other-crit","description":"d","check":"ok","required":true}],"delivery_scope":[{"key":"manual-item","title":"t","criteria_ids":["other-crit"]}]}`
	assertBadProposalRejectedNoLeak(t, rq, goalDrop.ID, 1, dropJSON, "research_proposal_rejected", canary)

	// An independent ordinary request still runs cleanly after research failures.
	var acpRan atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(_ context.Context, turn acp.Turn) (acp.TurnObservation, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("indep-sess", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.TurnObservation{}, err
			}
		}
		acpRan.Add(1)
		return acp.TurnObservation{PromptStarted: true, PromptFinished: true, StopReason: ptr("end_turn")}, nil
	}))
	if _, err := rq.f.s.MutateRequest(t.Context(), store.RequestTarget{Actor: domain.RequestOwner, Action: "create"}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: rq.project.ID, Goal: "Independent request after research failure",
	}); err != nil {
		t.Fatal(err)
	}
	stop := rq.startWorkers()
	acpEventually(t, func() bool { return acpRan.Load() == 1 })
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func assertCleanupPendingHaltsScheduling(t *testing.T) {
	t.Helper()
	rq := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-pending", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		return acp.ResearchTurnResult{Observation: acp.TurnObservation{PromptStarted: true}}, acp.ErrCleanupPending
	}))

	var acpRan atomic.Int32
	t.Cleanup(app.SetRunACPForTest(func(context.Context, acp.Turn) (acp.TurnObservation, error) {
		acpRan.Add(1)
		return acp.TurnObservation{}, nil
	}))

	goal := rq.createBrief("Unconfirmed descendant cleanup")
	rq.enqueueResearch(goal.ID, 0)

	workers := app.ACPWorkers{
		Config:     rq.cfg,
		Database:   rq.f.s,
		Paths:      local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile},
		OwnerToken: rq.ownerToken,
		Endpoint:   "http://127.0.0.1:1",
	}
	err := workers.Run(t.Context())
	if !errors.Is(err, acp.ErrCleanupPending) {
		t.Fatalf("expected ACPWorkers.Run to halt with acp.ErrCleanupPending, got %v", err)
	}
	view, readErr := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
	if readErr != nil || view.Research == nil || view.Research.State != domain.EpicResearchRunning {
		t.Fatalf("cleanup-pending attempt must keep running slot until CleanupLock recovery: %+v err=%v", view.Research, readErr)
	}
	if acpRan.Load() != 0 {
		t.Fatalf("unsafe scheduling continued after ErrCleanupPending: acpRan=%d", acpRan.Load())
	}
}

// TestEpicResearchQueueIsolationTimeoutRepoSwapCleanupAndCleanupPending
// verifies isolation unavailability, timeout, repository directory swap,
// runtime cleanup failure, and ErrCleanupPending halting unsafe scheduling.
func TestEpicResearchQueueIsolationTimeoutRepoSwapCleanupAndCleanupPending(t *testing.T) {
	// 1. Isolation unavailable -> failed before prompt.
	rqIso := newResearchQueueFixture(t, 30)
	var isoPromptCalls atomic.Int32
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return acp.ErrIsolationUnavailable }))
	t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		isoPromptCalls.Add(1)
		return acp.ResearchTurnResult{}, nil
	}))
	gIso := rqIso.createBrief("Isolation unavailable")
	rqIso.enqueueResearch(gIso.ID, 0)
	stopIso := rqIso.startWorkers()
	vIso := rqIso.waitResearchState(gIso.ID, domain.EpicResearchFailed)
	if err := stopIso(); err != nil {
		t.Fatal(err)
	}
	if vIso.Research.ReasonCode != "isolation_unavailable" || isoPromptCalls.Load() != 0 {
		t.Fatalf("unexpected isolation failure state: %+v calls=%d", vIso.Research, isoPromptCalls.Load())
	}

	// 2. Turn timeout -> failed cleanly with research_timeout.
	rqTimeout := newResearchQueueFixture(t, 1)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
	t.Cleanup(app.SetRunResearchACPForTest(func(runCtx context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-to", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		<-runCtx.Done()
		return acp.ResearchTurnResult{Observation: acp.TurnObservation{PromptStarted: true, FailureKind: acp.FailureTimeout}}, runCtx.Err()
	}))
	gTimeout := rqTimeout.createBrief("Timed out research")
	rqTimeout.enqueueResearch(gTimeout.ID, 0)
	stopTimeout := rqTimeout.startWorkers()
	vTimeout := rqTimeout.waitResearchState(gTimeout.ID, domain.EpicResearchFailed)
	if err := stopTimeout(); err != nil {
		t.Fatal(err)
	}
	if vTimeout.Research.ReasonCode != "research_timeout" || vTimeout.Goal.CurrentVersion != 0 {
		t.Fatalf("unexpected timeout state: %+v", vTimeout.Research)
	}

	// 3. Repository directory swapped (different RepoCommonDir) -> failed before prompt.
	rqSwap := newResearchQueueFixture(t, 30)
	gSwap := rqSwap.createBrief("Repo swapped before run")
	// Enqueue with a mismatched common dir (simulating directory replacement after enqueue).
	otherRepo := filepath.Join(t.TempDir(), "other-repo")
	if err := os.Mkdir(otherRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	initFixtureGitRepo(t, otherRepo)
	if _, err := rqSwap.f.s.EnqueueEpicResearch(t.Context(), domain.RequestOwner, gSwap.ID, uuid.NewV4().String(), store.EnqueueEpicResearchInput{
		ProjectID: rqSwap.project.ID, ExpectedVersion: 0, ProjectRoot: rqSwap.project.RootPath,
		RepoCommonDir: filepath.Join(otherRepo, ".git"), BaseSHA: rqSwap.baseSHA,
		Binding: store.EpicResearchBinding{Mode: "landlock", Fingerprint: strings.Repeat("a", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	var swapPromptCalls atomic.Int32
	t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		swapPromptCalls.Add(1)
		return acp.ResearchTurnResult{}, nil
	}))
	stopSwap := rqSwap.startWorkers()
	vSwap := rqSwap.waitResearchState(gSwap.ID, domain.EpicResearchFailed)
	if err := stopSwap(); err != nil {
		t.Fatal(err)
	}
	if vSwap.Research.ReasonCode != "project_repository_changed" || swapPromptCalls.Load() != 0 {
		t.Fatalf("unexpected repo swap state: %+v calls=%d", vSwap.Research, swapPromptCalls.Load())
	}

	// 4. Ephemeral runtime cleanup failure -> proposal NOT saved, attempt marked failed.
	rqClean := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-clean", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		return acp.ResearchTurnResult{Output: validProposalJSON("Must not persist on cleanup failure", "check")}, nil
	}))
	restoreCleanup := app.SetBeforeResearchCleanupForTest(func(_, runtimeRoot string) {
		// Replace runtimeRoot with a symlink so runtime cleanup fails closed on identity mismatch.
		_ = os.RemoveAll(runtimeRoot)
		_ = os.Symlink(t.TempDir(), runtimeRoot)
	})
	gClean := rqClean.createBrief("Cleanup failure blocks proposal")
	rqClean.enqueueResearch(gClean.ID, 0)
	stopClean := rqClean.startWorkers()
	vClean := rqClean.waitResearchState(gClean.ID, domain.EpicResearchFailed)
	restoreCleanup()
	if err := stopClean(); err != nil {
		t.Fatal(err)
	}
	if vClean.Research.ReasonCode != "research_cleanup_failed" || vClean.Goal.CurrentVersion != 0 {
		t.Fatalf("unexpected cleanup failure state: %+v", vClean)
	}

	// 5. ErrCleanupPending stops unsafe scheduling and retains running slot.
	assertCleanupPendingHaltsScheduling(t)
}

func setupResearchModeFixture(t *testing.T, mode acp.ResearchMode) *researchQueueFixture {
	t.Helper()
	rq := newResearchQueueFixture(t, 30)
	if mode == acp.ResearchNative {
		project := rq.cfg.Projects[rq.project.ID]
		project.Research = newNativeResearchFixture(t, "unused")
		rq.cfg.Projects[rq.project.ID] = project
	}
	return rq
}

func assertResearchSupervisionLostBeforePrepare(t *testing.T, mode acp.ResearchMode) {
	t.Helper()
	rq := setupResearchModeFixture(t, mode)
	var isoCalls, launches atomic.Int32
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error {
		isoCalls.Add(1)
		return nil
	}))
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error {
		return acp.ErrResearchSupervisionUnavailable
	}))
	t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		launches.Add(1)
		return acp.ResearchTurnResult{}, nil
	}))

	goal := rq.createBrief("Supervision unavailable before worktree prepare")
	rq.enqueueResearch(goal.ID, 0)
	stop := rq.startWorkers()
	view := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if view.Research.ReasonCode != "isolation_unavailable" || view.Goal.CurrentVersion != 0 || launches.Load() != 0 || isoCalls.Load() != 0 {
		t.Fatalf("mode %s: unexpected pre-prepare failure: %+v launches=%d isoCalls=%d", mode, view.Research, launches.Load(), isoCalls.Load())
	}
	worktreesRoot := filepath.Dir(rq.f.path) + ".worktrees"
	for _, sub := range []string{".research", ".research-runtime"} {
		if _, err := os.Lstat(filepath.Join(worktreesRoot, sub)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("mode %s: preflight created %s despite unavailable supervision: %v", mode, sub, err)
		}
	}
}

func assertResearchSupervisionLostBeforePrompt(t *testing.T, mode acp.ResearchMode) {
	t.Helper()
	rq := setupResearchModeFixture(t, mode)
	var supCalls, isoCalls, beforePromptCalls, promptsSent atomic.Int32
	var beforePromptErr error
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error {
		isoCalls.Add(1)
		return nil
	}))
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error {
		if supCalls.Add(1) == 1 {
			return nil
		}
		return acp.ErrResearchSupervisionUnavailable
	}))
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			beforePromptCalls.Add(1)
			if err := turn.BeforePrompt("sess-sup-lost", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				beforePromptErr = err
				return acp.ResearchTurnResult{}, err
			}
		}
		promptsSent.Add(1)
		return acp.ResearchTurnResult{Output: validProposalJSON("Must not prompt without supervision", "check")}, nil
	}))

	goal := rq.createBrief("Supervision lost right before BeforePrompt")
	rq.enqueueResearch(goal.ID, 0)
	stop := rq.startWorkers()
	view := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(beforePromptErr, acp.ErrResearchSupervisionUnavailable) ||
		beforePromptCalls.Load() != 1 || supCalls.Load() != 2 || promptsSent.Load() != 0 ||
		view.Research.ReasonCode != "isolation_unavailable" || view.Goal.CurrentVersion != 0 {
		t.Fatalf("mode %s: unexpected before-prompt failure: %+v err=%v sup=%d beforePrompt=%d prompts=%d",
			mode, view.Research, beforePromptErr, supCalls.Load(), beforePromptCalls.Load(), promptsSent.Load())
	}
	wantIso := int32(0)
	if mode == acp.ResearchLandlock {
		wantIso = 1
	}
	if isoCalls.Load() != wantIso {
		t.Fatalf("mode %s: isoCalls=%d, want %d", mode, isoCalls.Load(), wantIso)
	}
}

func assertLandlockIsolationLostBeforePrompt(t *testing.T) {
	t.Helper()
	rq := setupResearchModeFixture(t, acp.ResearchLandlock)
	var isoCalls, promptsSent atomic.Int32
	var beforePromptErr error
	t.Cleanup(app.SetProbeResearchSupervisionForTest(func() error { return nil }))
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error {
		if isoCalls.Add(1) == 1 {
			return nil
		}
		return acp.ErrIsolationUnavailable
	}))
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.Mode != acp.ResearchLandlock {
			return acp.ResearchTurnResult{}, errors.New("landlock mode unexpectedly changed")
		}
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-iso-lost", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				beforePromptErr = err
				return acp.ResearchTurnResult{}, err
			}
		}
		promptsSent.Add(1)
		return acp.ResearchTurnResult{Output: validProposalJSON("Must not prompt without Landlock", "check")}, nil
	}))

	goal := rq.createBrief("Landlock isolation lost before BeforePrompt")
	rq.enqueueResearch(goal.ID, 0)
	stop := rq.startWorkers()
	view := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(beforePromptErr, acp.ErrIsolationUnavailable) ||
		isoCalls.Load() != 2 || promptsSent.Load() != 0 ||
		view.Research.ReasonCode != "isolation_unavailable" || view.Goal.CurrentVersion != 0 {
		t.Fatalf("unexpected landlock before-prompt failure: %+v err=%v iso=%d prompts=%d",
			view.Research, beforePromptErr, isoCalls.Load(), promptsSent.Load())
	}
}

// TestEpicResearchQueueSupervisionLossBeforePrepareAndBeforePrompt verifies
// that losing process supervision fails both native and landlock attempts with
// isolation_unavailable, zero model prompts, and no proposal — both before
// worktree preparation and after the initial check right before BeforePrompt —
// while landlock without isolation stays fail-closed without switching modes.
func TestEpicResearchQueueSupervisionLossBeforePrepareAndBeforePrompt(t *testing.T) {
	for _, mode := range []acp.ResearchMode{acp.ResearchLandlock, acp.ResearchNative} {
		t.Run(string(mode)+"_supervision_lost_before_prepare", func(t *testing.T) {
			assertResearchSupervisionLostBeforePrepare(t, mode)
		})
		t.Run(string(mode)+"_supervision_lost_before_prompt", func(t *testing.T) {
			assertResearchSupervisionLostBeforePrompt(t, mode)
		})
	}
	t.Run("landlock_isolation_lost_before_prompt_without_mode_switch", assertLandlockIsolationLostBeforePrompt)
}

// TestBackgroundOperationsDispatchAndClaimEnablement verifies that the generic
// BackgroundOperations dispatcher rejects unknown/unregistered kinds, leaves
// research unclaimed when no handler is registered, preserves core claim
// limits/profile options, and runs research once the handler is registered.
func TestBackgroundOperationsDispatchAndClaimEnablement(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

	// 1. Empty dispatcher rejects unknown or unregistered background work and does not enable claim flags.
	emptyBG := app.NewBackgroundOperations()
	limits := map[string]int{rq.project.ID: 2}
	opts := store.ProjectWorkClaimOptions{MaxConcurrent: 2, ProjectLimits: limits, ReviewMaxRounds: 3}
	emptyBG.ApplyClaimOptions(&opts)
	if opts.IncludeResearch || opts.MaxConcurrent != 2 || opts.ReviewMaxRounds != 3 || opts.ProjectLimits[rq.project.ID] != 2 {
		t.Fatalf("empty dispatcher mutated core claim options: %+v", opts)
	}
	if err := emptyBG.Run(t.Context(), rq.cfg.Projects[rq.project.ID], &store.ClaimedProjectWork{}, nil, nil); !errors.Is(err, app.ErrUnsupportedBackgroundWork) {
		t.Fatalf("expected ErrUnsupportedBackgroundWork for unknown kind, got %v", err)
	}
	if err := emptyBG.Run(t.Context(), rq.cfg.Projects[rq.project.ID], &store.ClaimedProjectWork{Research: &store.ClaimedEpicResearch{}}, nil, nil); !errors.Is(err, app.ErrUnsupportedBackgroundWork) {
		t.Fatalf("expected ErrUnsupportedBackgroundWork for unregistered research handler, got %v", err)
	}

	// 2. With empty BackgroundWork, queued research stays queued (not claimed).
	goal := rq.createBrief("Dispatcher claim toggle check")
	rq.enqueueResearch(goal.ID, 0)
	ctxEmpty, cancelEmpty := context.WithCancel(t.Context())
	emptyWorkers := app.ACPWorkers{
		Config:         rq.cfg,
		Database:       rq.f.s,
		Paths:          local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile},
		OwnerToken:     rq.ownerToken,
		Endpoint:       "http://127.0.0.1:1",
		BackgroundWork: emptyBG,
	}
	doneEmpty := make(chan error, 1)
	go func() { doneEmpty <- emptyWorkers.Run(ctxEmpty) }()
	time.Sleep(150 * time.Millisecond)
	cancelEmpty()
	if err := <-doneEmpty; err != nil {
		t.Fatal(err)
	}
	vQueued, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
	if err != nil || vQueued.Research == nil || vQueued.Research.State != domain.EpicResearchQueued {
		t.Fatalf("expected research to remain queued without handler, got %+v err=%v", vQueued.Research, err)
	}

	// 3. With the research handler registered, ACPWorkers claims and proposes cleanly.
	t.Cleanup(app.SetRunResearchACPForTest(func(_ context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		if turn.BeforePrompt != nil {
			if err := turn.BeforePrompt("sess-bg", acp.SessionInfo{Adapter: ptr("codex")}); err != nil {
				return acp.ResearchTurnResult{}, err
			}
		}
		return acp.ResearchTurnResult{Output: validProposalJSON("Dispatched research proposal", "Verified check")}, nil
	}))
	stop := rq.startWorkers()
	vProp := rq.waitResearchState(goal.ID, domain.EpicResearchProposed)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if vProp.Goal.CurrentVersion != 1 || vProp.Research.ProducedVersion != 1 {
		t.Fatalf("expected dispatched research proposal v1, got %+v", vProp)
	}
}

func installExecutableResearchAgentCopy(t *testing.T) string {
	t.Helper()
	src, err := filepath.Abs("../acp/testdata/agent.py")
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G304 -- Test fixture source in repository tree.
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(binDir, "epic-research-agent")
	// #nosec G306,G703 -- Executable test fixture script in test-owned temp directory.
	if err := os.WriteFile(dst, data, 0o700); err != nil {
		t.Fatal(err)
	}
	return dst
}

// TestEpicResearchQueueLiveLandlockAdapter runs the real isolated
// ResearchExecutor and agent.py executable copy under host Landlock+seccomp
// (without mocking RunResearch or ProbeResearchIsolation), verifying v1 and
// v2 revision on supported hosts and clean fail-closed rejection on unsupported
// hosts.
func TestEpicResearchQueueLiveLandlockAdapter(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	// Add README.txt so agent.py's read_only mode reads a committed project file.
	if err := os.WriteFile(filepath.Join(rq.project.RootPath, "README.txt"), []byte("live-landlock-base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCmd(t, rq.project.RootPath, "add", "README.txt")
	gitFixtureCmd(t, rq.project.RootPath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "add readme")
	rq.baseSHA = gitFixtureCmd(t, rq.project.RootPath, "rev-parse", "HEAD")

	agentCopy := installExecutableResearchAgentCopy(t)
	projCfg := rq.cfg.Projects[rq.project.ID]
	projCfg.Coordinator = acp.Profile{
		Command: []string{agentCopy, "epic-research-e2e"},
		Home:    rq.coordHome,
		Model:   "gpt-6.2-astra",
		Level:   &acp.Level{ID: "reasoning_effort", Value: "high"},
	}
	rq.cfg.Projects[rq.project.ID] = projCfg

	goal := rq.createBrief("Revoke active user sessions on password reset")
	att1 := rq.enqueueResearch(goal.ID, 0)
	// Advance HEAD after enqueueing to prove the live worker inspects the
	// pinned commit SHA rather than the repository's newer current HEAD.
	if err := os.WriteFile(filepath.Join(rq.project.RootPath, "README.txt"), []byte("newer-head-after-enqueue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitFixtureCmd(t, rq.project.RootPath, "add", "README.txt")
	gitFixtureCmd(t, rq.project.RootPath, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "advance head after enqueue")
	stop := rq.startWorkers()

	probeErr := acp.ProbeResearchIsolation()
	if os.Getenv("ARTEL_CI_NO_LANDLOCK") == "1" {
		if !errors.Is(probeErr, acp.ErrIsolationUnavailable) {
			_ = stop()
			t.Fatalf("CI requires unavailable research isolation in this guest, got %v", probeErr)
		}
	}
	if probeErr != nil {
		vFail := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		if vFail.Research.ReasonCode != "isolation_unavailable" || vFail.Goal.CurrentVersion != 0 {
			t.Fatalf("expected clean isolation_unavailable failure on unsupported host, got %+v", vFail)
		}
		return
	}

	v1 := rq.waitResearchState(goal.ID, domain.EpicResearchProposed)
	assertProposedEpicVersion(t, v1, 1, att1.AttemptID, rq.baseSHA, 0)
	if !strings.Contains(v1.Versions[0].Criteria[0].Check, "live-landlock-base") ||
		strings.Contains(v1.Versions[0].Criteria[0].Check, "newer-head-after-enqueue") {
		t.Fatalf("v1 proposal did not inspect pinned commit README line: %+v", v1.Versions[0].Criteria)
	}

	const feedback = "Проверь также уже открытую сессию"
	if _, err := rq.f.s.DecideEpicGoal(t.Context(), domain.RequestOwner, goal.ID, uuid.NewV4().String(), store.DecideEpicGoalInput{
		ProjectID: rq.project.ID, ExpectedVersion: 1, Decision: domain.EpicGoalDecisionChangesRequested, Comment: feedback,
	}); err != nil {
		t.Fatal(err)
	}
	att2 := rq.enqueueResearch(goal.ID, 1)
	var v2 domain.EpicGoalView
	acpEventually(t, func() bool {
		v, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
		if err != nil || v.Goal.CurrentVersion != 2 || v.Research == nil || v.Research.State != domain.EpicResearchProposed {
			return false
		}
		v2 = v
		return true
	})
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	assertProposedEpicVersion(t, v2, 2, att2.AttemptID, rq.baseSHA, 2)
	if !strings.Contains(v2.Versions[1].Criteria[0].Check, feedback) {
		t.Fatalf("v2 proposal did not incorporate owner feedback: %+v", v2.Versions[1].Criteria)
	}
}

// TestEpicResearchQueueBeforePromptHonorsTurnDeadline verifies that when the
// bounded turn deadline expires while BeforePrompt is waiting on the project
// lock, StartEpicResearchPrompt is never committed and the attempt finishes
// cleanly as setup->failed (research_timeout) rather than running/unknown.
func TestEpicResearchQueueBeforePromptHonorsTurnDeadline(t *testing.T) {
	rq := newResearchQueueFixture(t, 1)
	t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))

	paths := local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile}
	workspaces := app.NewRequestWorkspaces(rq.f.s, paths.DataDir)

	var beforeErr error
	t.Cleanup(app.SetRunResearchACPForTest(func(runCtx context.Context, turn acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		unlock, err := workspaces.LockProject(t.Context(), rq.project.RootPath)
		if err != nil {
			return acp.ResearchTurnResult{}, err
		}
		go func() {
			<-runCtx.Done()
			time.Sleep(50 * time.Millisecond)
			unlock()
		}()
		if turn.BeforePrompt != nil {
			beforeErr = turn.BeforePrompt("sess-deadline", acp.SessionInfo{Adapter: ptr("codex")})
			return acp.ResearchTurnResult{Observation: acp.TurnObservation{FailureKind: acp.FailureTimeout}}, beforeErr
		}
		return acp.ResearchTurnResult{}, errors.New("missing BeforePrompt")
	}))

	goal := rq.createBrief("Deadline expires during BeforePrompt lock wait")
	att := rq.enqueueResearch(goal.ID, 0)
	claimed, err := rq.f.s.ClaimProjectWork(t.Context(), rq.project.ID, store.ProjectWorkClaimOptions{MaxConcurrent: 1, IncludeResearch: true})
	if err != nil || claimed == nil || claimed.Research == nil || claimed.Research.AttemptID != att.AttemptID {
		t.Fatalf("claim research failed: %+v err=%v", claimed, err)
	}
	handler := app.NewEpicResearchQueueHandler(rq.f.s, paths, "inst-deadline", rq.cfg)
	if err := handler.Run(t.Context(), rq.cfg.Projects[rq.project.ID], claimed.Research, nil, workspaces); err != nil {
		t.Fatalf("handler.Run returned unexpected error: %v", err)
	}
	if !errors.Is(beforeErr, context.DeadlineExceeded) {
		t.Fatalf("expected BeforePrompt to fail with context.DeadlineExceeded, got %v", beforeErr)
	}
	view, err := rq.f.s.ReadEpicGoal(t.Context(), rq.project.ID, goal.ID)
	if err != nil || view.Research == nil || view.Research.State != domain.EpicResearchFailed || view.Research.ReasonCode != "research_timeout" {
		t.Fatalf("expected setup->failed research_timeout without entering running/unknown, got %+v err=%v", view.Research, err)
	}
}

func TestEpicResearchQueueSecondarySymlinkRetargetAndResearchPATH(t *testing.T) {
	t.Run("secondary_symlink_retarget_after_enqueue_fails_before_launch", testEpicResearchSecondarySymlinkRetarget)
	t.Run("landlock_research_uses_fixed_path_without_artelctl_dir", testEpicResearchFixedPATH)
}

func testEpicResearchSecondarySymlinkRetarget(t *testing.T) {
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatal(err)
	}
	rq := newResearchQueueFixture(t, 30)
	project := rq.cfg.Projects[rq.project.ID]
	native := newNativeResearchFixture(t, "unused")
	dir := t.TempDir()
	cliV1 := filepath.Join(dir, "codex-v1")
	cliV2 := filepath.Join(dir, "codex-v2")
	for _, p := range []string{cliV1, cliV2} {
		// #nosec G306 -- Synthetic executable fixture in temp directory.
		if err := os.WriteFile(p, []byte("synthetic-codex"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cliLink := filepath.Join(dir, "codex-link")
	if err := os.Symlink(cliV1, cliLink); err != nil {
		t.Fatal(err)
	}
	native.Profile.Command = []string{envBin, "CODEX_PATH=" + cliLink, "/usr/bin/python3", "unused"}
	project.Research = native
	rq.cfg.Projects[rq.project.ID] = project

	goal := rq.createBrief("Pin secondary symlink target at enqueue")
	queued := rq.enqueueResearch(goal.ID, 0)

	// Retarget CODEX_PATH symlink after enqueue without changing command[0] or config.
	if err := os.Remove(cliLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cliV2, cliLink); err != nil {
		t.Fatal(err)
	}

	var launches atomic.Int32
	t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
		launches.Add(1)
		return acp.ResearchTurnResult{}, nil
	}))
	stop := rq.startWorkers()
	view := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if view.Research.AttemptID != queued.AttemptID || view.Research.ReasonCode != "research_policy_changed" ||
		view.Goal.CurrentVersion != 0 || launches.Load() != 0 {
		t.Fatalf("secondary symlink retarget reached adapter: %+v launches=%d", view.Research, launches.Load())
	}
}

func testEpicResearchFixedPATH(t *testing.T) {
	rq := newResearchQueueFixture(t, 30)
	ctlDir := t.TempDir()
	ctlBin := filepath.Join(ctlDir, "artelctl")
	customInterp := filepath.Join(ctlDir, "artel-only-interp")
	for _, p := range []string{ctlBin, customInterp} {
		// #nosec G306 -- Synthetic executable fixture in temp directory.
		if err := os.WriteFile(p, []byte("synthetic-bin"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	shebangAdapter := filepath.Join(t.TempDir(), "adapter-using-artelctl-path")
	// #nosec G306 -- Synthetic executable fixture in temp directory.
	if err := os.WriteFile(shebangAdapter, []byte("#!/usr/bin/env artel-only-interp\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	rq.cfg.Artelctl = ctlBin
	project := rq.cfg.Projects[rq.project.ID]
	project.Coordinator.Command = []string{shebangAdapter}
	rq.cfg.Projects[rq.project.ID] = project

	paths := local.Paths{DataDir: filepath.Dir(rq.f.path), TokenFile: rq.tokenFile}
	readiness := app.NewProjectReadiness(rq.f.s, paths, "", true, rq.cfg)

	// Ordinary project readiness succeeds because dirname(artelctl) is on role PATH.
	rep, err := readiness.Check(t.Context(), rq.project.ID)
	if err != nil || !rep.Ready || rep.Checks.ACP.Coordinator.Status != app.CheckPass {
		t.Fatalf("expected ordinary role readiness to find interpreter via dirname(artelctl), got rep=%+v err=%v", rep.Checks.ACP, err)
	}
	// Research binding rejects specifically because interpreter is missing on researchFixedPATH
	// (not merely because of Landlock allow-list coverage).
	_, err = readiness.ResearchBinding(rq.project.ID, rq.project.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: rq.commonDir, WorktreesRoot: ""})
	if err == nil || !strings.Contains(err.Error(), "not available on launch PATH") {
		t.Fatalf("expected research binding interpreter-not-found on researchFixedPATH, got %v", err)
	}
	// Verify the same fixed-PATH rejection in native mode where Landlock allow-list does not apply.
	native := newNativeResearchFixture(t, "unused")
	native.Profile.Command = []string{shebangAdapter}
	project.Research = native
	rq.cfg.Projects[rq.project.ID] = project
	readinessNative := app.NewProjectReadiness(rq.f.s, paths, "", true, rq.cfg)
	_, err = readinessNative.ResearchBinding(rq.project.ID, rq.project.RootPath, worktree.ProjectInspection{ObjectFormat: "sha1", RepoCommonDir: rq.commonDir, WorktreesRoot: ""})
	if err == nil || !strings.Contains(err.Error(), "not available on launch PATH") {
		t.Fatalf("expected native research binding interpreter-not-found on researchFixedPATH, got %v", err)
	}
}

func TestEpicResearchQueueLaunchPinMismatchClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		runErr     error
		wantReason string
	}{
		{
			name:       "clean_cleanup_maps_to_policy_changed",
			runErr:     &acp.LaunchError{Code: "launch_pin_mismatch", Message: "research adapter dependencies changed after policy checks"},
			wantReason: "research_policy_changed",
		},
		{
			name: "cleanup_failure_keeps_priority",
			runErr: errors.Join(
				&acp.LaunchError{Code: "launch_pin_mismatch", Message: "research adapter dependencies changed after policy checks"},
				worktree.ErrResearchCleanupFailed,
			),
			wantReason: "research_cleanup_failed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rq := newResearchQueueFixture(t, 30)
			t.Cleanup(app.SetProbeResearchIsolationForTest(func() error { return nil }))
			goal := rq.createBrief("Classify pin mismatch: " + tc.name)
			rq.enqueueResearch(goal.ID, 0)
			t.Cleanup(app.SetRunResearchACPForTest(func(context.Context, acp.ResearchTurn) (acp.ResearchTurnResult, error) {
				return acp.ResearchTurnResult{Observation: acp.TurnObservation{FailureKind: acp.FailurePreflight}}, tc.runErr
			}))
			stop := rq.startWorkers()
			view := rq.waitResearchState(goal.ID, domain.EpicResearchFailed)
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if view.Research == nil || view.Research.ReasonCode != tc.wantReason || view.Goal.CurrentVersion != 0 {
				t.Fatalf("got research=%+v version=%d, want reason=%q version=0", view.Research, view.Goal.CurrentVersion, tc.wantReason)
			}
		})
	}
}
