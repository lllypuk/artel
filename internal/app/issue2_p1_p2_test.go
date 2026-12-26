package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

func openIssue2TestStore(t *testing.T, dataDir string) *store.Store {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(t.Context(), filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func completeSingleCardRequest(
	t *testing.T,
	s *store.Store,
	ws *RequestWorkspaces,
	reqID string,
	filename, content string,
	checksToPass []string,
	checksToWaive []string,
) (headSHA string, started domain.Request) {
	t.Helper()
	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action:    "start",
		Actor:     domain.Coordinator,
		RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatalf("start %s: %v", reqID, err)
	}
	if err := json.Unmarshal(res.Body, &started); err != nil || started.Workspace == nil {
		t.Fatalf("decode started: %v (%s)", err, res.Body)
	}

	cardRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action:    "add-card",
		Actor:     domain.Coordinator,
		RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{Title: "implement " + filename})
	if err != nil {
		t.Fatalf("add-card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}

	// Developer starts card, writes file, commits, submits.
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1}); err != nil {
		t.Fatalf("move development: %v", err)
	}
	if err := os.WriteFile(filepath.Join(started.Workspace.Path, filename), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, started.Workspace.Path, "add", filename)
	runAcceptanceTestGit(t, started.Workspace.Path, "commit", "-m", "add "+filename)
	headSHA = runAcceptanceTestGit(t, started.Workspace.Path, "rev-parse", "HEAD")

	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headSHA}); err != nil {
		t.Fatalf("move review: %v", err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "verified card",
	}); err != nil {
		t.Fatalf("accept card: %v", err)
	}

	if len(checksToPass) > 0 || len(checksToWaive) > 0 {
		runAndSettleTestChecks(t, s, ws, started.ProjectID, reqID, card.ID, headSHA, checksToPass, checksToWaive)
	}

	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "close", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     headSHA,
		Verification: "verified " + filename,
		Summary:      "completed " + filename,
		CardVersions: []string{card.ID + "@4"},
	}); err != nil {
		t.Fatalf("close %s: %v", reqID, err)
	}
	return headSHA, started
}

func runAndSettleTestChecks(
	t *testing.T,
	s *store.Store,
	ws *RequestWorkspaces,
	projectID, reqID, cardID, headSHA string,
	checksToPass, checksToWaive []string,
) {
	t.Helper()
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID,
	}, uuid.NewV4().String(), store.RequestInput{
		Revision:     headSHA,
		CardVersions: []string{cardID + "@4"},
	}); err != nil {
		t.Fatalf("run-checks: %v", err)
	}
	for range len(checksToPass) + len(checksToWaive) {
		work, err := s.ClaimProjectWork(t.Context(), projectID, store.ProjectWorkClaimOptions{})
		if err != nil {
			t.Fatalf("claim check: %v", err)
		}
		if work == nil || work.AcceptanceCheck == nil {
			break
		}
		claimed := work.AcceptanceCheck
		exitCode := 0
		state := domain.AcceptanceCheckPassed
		summary := "passed in isolated verifier"
		if slices.Contains(checksToWaive, claimed.Run.CheckID) {
			exitCode = 1
			state = domain.AcceptanceCheckUnavailable
			summary = "browser unavailable during pilot"
		}
		if _, err := s.FinishAcceptanceCheck(t.Context(), claimed, store.AcceptanceCheckFinish{
			State: state, ExitCode: &exitCode, Summary: summary,
		}); err != nil {
			t.Fatalf("finish check %s: %v", claimed.Run.CheckID, err)
		}
	}
	for _, checkID := range checksToWaive {
		if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
			Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: checkID,
		}, uuid.NewV4().String(), store.RequestInput{
			CriteriaVersion: 1,
			Revision:        headSHA,
			Scope:           "pilot",
			Reason:          "browser check deferred to follow-up",
		}); err != nil {
			t.Fatalf("waive-check %s: %v", checkID, err)
		}
	}
}

// Observable failures (P1.1 + Navigator #183, #184, #188):
//  1. Follow-up must anchor strictly to parent.result.revision even when project
//     HEAD moves before start and across daemon restarts (never fallback to HEAD).
//  2. Follow-up carries project baseline + parent criteria with waivers cleared,
//     records waived checks in carried_unmet_checks + carried_notes, and rejects
//     profile conflicts without partial creation.
//  3. Follow-up explicitly pins all 4 remote delivery permissions to false even
//     when the project policy allows publish/merge now or enables them later.
//  4. RequestChain computes both local diff (X..Y) and combined diff (A.base..Y).
func TestFollowUpFromVerifiedRevisionIgnoresHeadDriftAndDeniesDeliveryInheritance(t *testing.T) {
	repoDir, baseMain := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)

	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, []domain.AcceptanceCheckSpec{
		{ID: "art_js", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_art"},
	})
	allowPub := true
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), proj.ID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion: 0,
		PublishBranch:   &allowPub,
	}); err != nil {
		t.Fatal(err)
	}

	rt := newTestCheckRuntime(t, dataDir, proj.ID, map[string]acp.DeliveryCheck{
		"p_art": {Command: []string{"/bin/true"}},
		"p_br":  {Command: []string{"/bin/true"}},
	})
	ws := NewRequestWorkspacesWithRuntime(s, dataDir, rt)

	// Create parent request A with an extra browser check, pass art_js, waive br_form.
	resA, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
		uuid.NewV4().String(), store.RequestInput{
			ProjectID: proj.ID,
			Goal:      "parent feature A",
			AcceptanceChecks: []domain.AcceptanceCheckSpec{
				{ID: "br_form", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
			},
		})
	if err != nil {
		t.Fatal(err)
	}
	var reqA domain.Request
	if err := json.Unmarshal(resA.Body, &reqA); err != nil {
		t.Fatal(err)
	}
	shaX, _ := completeSingleCardRequest(t, s, ws, reqA.ID, "feature_a.txt", "a\n", []string{"art_js"}, []string{"br_form"})

	// Advance project HEAD (main) to an unrelated commit M2 BEFORE creating/starting B.
	if err := os.WriteFile(filepath.Join(repoDir, "unrelated_main.txt"), []byte("main moved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, repoDir, "add", "unrelated_main.txt")
	runAcceptanceTestGit(t, repoDir, "commit", "-m", "advance main to M2")
	shaM2 := runAcceptanceTestGit(t, repoDir, "rev-parse", "HEAD")
	if shaM2 == baseMain || shaM2 == shaX {
		t.Fatalf("expected distinct SHAs: base=%s X=%s M2=%s", baseMain, shaX, shaM2)
	}

	// Reject follow-up that tries to pass delivery_limit.
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqA.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Goal:          "should fail",
		DeliveryLimit: &domain.RequestDeliveryLimit{PublishBranch: &allowPub},
	}); err == nil {
		t.Fatal("expected follow-up with delivery_limit to be rejected")
	}

	// Create follow-up request B from A.
	fuKey := uuid.NewV4().String()
	resB, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqA.ID,
	}, fuKey, store.RequestInput{
		Goal:  "follow-up B to satisfy browser check",
		Notes: []string{"verify real browser click flow"},
	})
	if err != nil {
		t.Fatalf("create follow-up B: %v", err)
	}
	var fu domain.FollowUpCreateResult
	if err := json.Unmarshal(resB.Body, &fu); err != nil {
		t.Fatal(err)
	}
	assertFollowUpMetadataAndDeliveryDenial(t, s, proj.ID, reqA.ID, shaX, fu)

	// Simulate daemon restart before starting B, while main is at M2!
	_ = s.Close()
	s2 := openIssue2TestStore(t, dataDir)
	ws2 := NewRequestWorkspacesWithRuntime(s2, dataDir, rt)

	shaY, startedB := completeSingleCardRequest(t, s2, ws2, fu.Request.ID, "feature_b.txt", "b\n", []string{"art_js", "br_form"}, nil)
	assertFollowUpBranchAndChainDiff(t, s2, ws2, rt, dataDir, reqA.ID, fu.Request.ID, baseMain, shaX, shaM2, shaY, startedB)
}

func assertFollowUpMetadataAndDeliveryDenial(t *testing.T, s *store.Store, projectID, parentID, shaX string, fu domain.FollowUpCreateResult) {
	t.Helper()
	if fu.DeliveryPermissionsInherited {
		t.Fatal("expected delivery_permissions_inherited=false")
	}
	if fu.Continuation.ParentRequestID != parentID || fu.Continuation.RootRequestID != parentID ||
		fu.Continuation.ChainDepth != 1 || fu.Continuation.PinnedBaseRevision != shaX {
		t.Fatalf("unexpected continuation metadata: %+v", fu.Continuation)
	}
	if !slices.Equal(fu.Continuation.CarriedUnmetChecks, []string{"br_form"}) {
		t.Fatalf("expected carried_unmet_checks=[br_form], got %+v", fu.Continuation.CarriedUnmetChecks)
	}
	if fu.Request.AcceptanceCriteria == nil || len(fu.Request.AcceptanceCriteria.Checks) != 2 {
		t.Fatalf("expected both baseline + parent checks carried over, got %+v", fu.Request.AcceptanceCriteria)
	}
	if !slices.Contains(fu.Continuation.CarriedNotes, "verify real browser click flow") {
		t.Fatalf("expected owner note in carried_notes, got %+v", fu.Continuation.CarriedNotes)
	}
	allowAll := true
	if _, err := s.SetProjectDeliveryPolicy(t.Context(), projectID, uuid.NewV4().String(), store.SetProjectDeliveryPolicyInput{
		ExpectedVersion:   1,
		PublishBranch:     &allowAll,
		CreatePullRequest: &allowAll,
		MergeTargetBranch: &allowAll,
		Release:           &allowAll,
	}); err != nil {
		t.Fatal(err)
	}
	effPolicy, err := s.RequestDeliveryPolicy(t.Context(), fu.Request.ID)
	if err != nil {
		t.Fatal(err)
	}
	if effPolicy.Effective.PublishBranch || effPolicy.Effective.CreatePullRequest ||
		effPolicy.Effective.MergeTargetBranch || effPolicy.Effective.Release {
		t.Fatalf("expected all 4 remote delivery permissions explicitly denied on follow-up, got %+v", effPolicy.Effective)
	}
}

func assertFollowUpBranchAndChainDiff(
	t *testing.T,
	s2 *store.Store,
	ws2 *RequestWorkspaces,
	rt *ACPRuntime,
	dataDir, reqAID, reqBID, baseMain, shaX, shaM2, shaY string,
	startedB domain.Request,
) {
	t.Helper()
	if startedB.Workspace.BaseRevision != shaX {
		t.Fatalf("follow-up B base_revision = %s, want pinned parent result %s (not main HEAD %s)", startedB.Workspace.BaseRevision, shaX, shaM2)
	}
	if _, err := os.Stat(filepath.Join(startedB.Workspace.Path, "unrelated_main.txt")); !os.IsNotExist(err) {
		t.Fatalf("follow-up B unexpectedly inherited unrelated main HEAD file!")
	}
	if _, err := os.Stat(filepath.Join(startedB.Workspace.Path, "feature_a.txt")); err != nil {
		t.Fatalf("follow-up B missing parent file feature_a.txt: %v", err)
	}
	readiness := NewProjectReadinessWithRuntime(s2, local.Paths{DataDir: dataDir}, "inst-1", rt)
	chain, err := ws2.InspectRequestChain(t.Context(), reqBID, readiness)
	if err != nil {
		t.Fatalf("InspectRequestChain: %v", err)
	}
	if len(chain.Nodes) != 2 || chain.RootRequestID != reqAID || chain.TargetRequestID != reqBID {
		t.Fatalf("unexpected chain nodes: %+v", chain)
	}
	if chain.LocalDiff == nil || !chain.LocalDiff.Available || chain.LocalDiff.Range != shaX+".."+shaY ||
		!slices.Equal(chain.LocalDiff.Files, []string{"feature_b.txt"}) {
		t.Fatalf("unexpected local diff: %+v", chain.LocalDiff)
	}
	if chain.CombinedDiff == nil || !chain.CombinedDiff.Available || chain.CombinedDiff.Range != baseMain+".."+shaY ||
		!slices.Contains(chain.CombinedDiff.Files, "feature_a.txt") || !slices.Contains(chain.CombinedDiff.Files, "feature_b.txt") {
		t.Fatalf("unexpected combined diff: %+v", chain.CombinedDiff)
	}
	if chain.TeamSuggestion == nil {
		t.Fatal("expected live team_suggestion in chain")
	}
}

// Observable failure (P1.2 + Navigator #189):
// Card acceptance, verification readiness, environment unavailability, and
// final result readiness must remain distinct across todo, ready-for-checks,
// unavailable verifier, checks-passed-awaiting-revmux, ready-to-close, and done.
func TestSeparatedProgressSummaryDistinguishesCardsChecksEnvAndResult(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeRevmux, []domain.AcceptanceCheckSpec{
		{ID: "br_form", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	})
	rt := newTestCheckRuntime(t, dataDir, proj.ID, map[string]acp.DeliveryCheck{
		"p_br": {Command: []string{"/bin/true"}},
	})
	ws := NewRequestWorkspacesWithRuntime(s, dataDir, rt)

	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
		uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "status taxonomy"})
	if err != nil {
		t.Fatal(err)
	}
	var created domain.Request
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatal(err)
	}

	readShow := func() domain.Request {
		v, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: created.ID}, store.RequestQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return v.(domain.Request)
	}

	// 1. Todo request with criteria: NOT ready for checks!
	r0 := readShow()
	if r0.Progress == nil ||
		r0.Progress.CardsAcceptance != domain.CardAcceptanceNoCards ||
		r0.Progress.VerificationReadiness != domain.VerificationNotReadyForChecks ||
		r0.Progress.EnvironmentStatus != domain.EnvironmentAvailable ||
		r0.Progress.ResultReadiness != domain.ResultNotReady {
		t.Fatalf("unexpected todo progress: %+v", r0.Progress)
	}

	cardID, headSHA := startAndAcceptSingleTestCard(t, ws, created.ID)

	// 2. Card accepted, checks not run yet: ready_for_checks + awaiting_verification.
	r1 := readShow()
	if r1.Progress.CardsAcceptance != domain.CardAcceptanceAllAccepted ||
		r1.Progress.VerificationReadiness != domain.VerificationReadyForChecks ||
		r1.Progress.ResultReadiness != domain.ResultAwaitingVerification {
		t.Fatalf("unexpected ready-for-checks progress: %+v", r1.Progress)
	}

	// 3. Verifier unavailable: environment_status=unavailable & result_readiness=environment_unavailable!
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: created.ID}, uuid.NewV4().String(), store.RequestInput{Revision: headSHA, CardVersions: []string{cardID + "@4"}}); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimProjectWork(t.Context(), proj.ID, store.ProjectWorkClaimOptions{})
	if err != nil || work == nil || work.AcceptanceCheck == nil {
		t.Fatalf("claim check: %v %v", work, err)
	}
	if _, err := s.FinishAcceptanceCheck(t.Context(), work.AcceptanceCheck, store.AcceptanceCheckFinish{
		State: domain.AcceptanceCheckUnavailable, Summary: "chromium binary missing",
	}); err != nil {
		t.Fatal(err)
	}
	assertUnavailableThenWaivedAwaitingRevmux(t, ws, created.ID, headSHA, readShow)
}

func startAndAcceptSingleTestCard(t *testing.T, ws *RequestWorkspaces, reqID string) (cardID, headSHA string) {
	t.Helper()
	startRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	var started domain.Request
	_ = json.Unmarshal(startRes.Body, &started)
	cardRes, _ := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), store.RequestInput{Title: "c1"})
	var card domain.RequestCard
	_ = json.Unmarshal(cardRes.Body, &card)
	_, _ = ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1})
	_ = os.WriteFile(filepath.Join(started.Workspace.Path, "x.txt"), []byte("x\n"), 0o600)
	runAcceptanceTestGit(t, started.Workspace.Path, "add", "x.txt")
	runAcceptanceTestGit(t, started.Workspace.Path, "commit", "-m", "x")
	headSHA = runAcceptanceTestGit(t, started.Workspace.Path, "rev-parse", "HEAD")
	_, _ = ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: card.ID, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: headSHA})
	_, _ = ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
	return card.ID, headSHA
}

func assertUnavailableThenWaivedAwaitingRevmux(t *testing.T, ws *RequestWorkspaces, reqID, headSHA string, readShow func() domain.Request) {
	t.Helper()
	r2 := readShow()
	if r2.Progress.VerificationReadiness != domain.VerificationEnvUnavailable ||
		r2.Progress.EnvironmentStatus != domain.EnvironmentUnavailable ||
		r2.Progress.ResultReadiness != domain.ResultEnvUnavailable ||
		len(r2.Progress.EnvironmentUnavailableReasons) == 0 {
		t.Fatalf("unexpected environment-unavailable progress: %+v", r2.Progress)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "br_form"}, uuid.NewV4().String(), store.RequestInput{
		CriteriaVersion: 1, Revision: headSHA, Scope: "pilot", Reason: "manual check",
	}); err != nil {
		t.Fatal(err)
	}
	r3 := readShow()
	if r3.Progress.VerificationReadiness != domain.VerificationChecksSatisfied ||
		r3.Progress.EnvironmentStatus != domain.EnvironmentAvailable ||
		!r3.Progress.ReviewRequired || r3.Progress.ReviewSatisfied ||
		r3.Progress.ResultReadiness != domain.ResultAwaitingVerification {
		t.Fatalf("checks satisfied without revmux must remain awaiting_verification, got %+v", r3.Progress)
	}
}

// Observable failure (P2.1 + Navigator #189):
// Preflight must inspect executor and verifier environments strictly in their
// effective runtime PATHs without executing sentinel binaries or models,
// catching missing required tools and missing required repo paths.
func TestProjectPreflightChecksExecutorAndVerifierEnvironmentsWithoutExecution(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, []domain.AcceptanceCheckSpec{
		{ID: "js_bundle", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_js"},
	})

	// Sentinel verifier script that MUST NEVER be executed during preflight.
	verifierDir := t.TempDir()
	agentDir := t.TempDir()
	marker := filepath.Join(verifierDir, "executed.marker")
	sentinel := writeTestExecScript(t, verifierDir, "sentinel-verifier", "#!/bin/sh\ntouch "+marker+"\nexit 0\n")
	fakeAgent := writeTestExecScript(t, agentDir, "fake-agent", "#!/bin/sh\ntouch "+marker+"\nexit 0\n")
	coordHome := filepath.Join(t.TempDir(), "coord-home")
	devHome := filepath.Join(t.TempDir(), "dev-home")
	_ = os.Mkdir(coordHome, 0o700)
	_ = os.Mkdir(devHome, 0o700)

	makeCfg := func(reqTools, reqPaths []string) acp.Config {
		return acp.Config{
			Artelctl: fakeAgent,
			Projects: map[string]acp.Project{
				proj.ID: {
					Coordinator: acp.Profile{Command: []string{fakeAgent}, Home: coordHome, Model: "m1", RequiredTools: []string{"sh"}},
					Developer:   acp.Profile{Command: []string{fakeAgent}, Home: devHome, Model: "m1"},
					DeliveryChecks: &acp.DeliveryChecksConfig{
						Default:        "p_js",
						TimeoutSeconds: 10,
						Checks: map[string]acp.DeliveryCheck{
							"p_js": {
								Command:       []string{sentinel},
								Isolation:     acp.DeliveryCheckIsolationExternal,
								RequiredTools: reqTools,
								RequiredPaths: reqPaths,
							},
						},
					},
				},
			},
		}
	}

	// 1. Missing verifier tool + missing repo path -> ready=false, environment_status=unavailable.
	readinessBad := NewProjectReadiness(s, local.Paths{DataDir: dataDir}, "inst", true, makeCfg(
		[]string{"definitely-missing-tool-xyz"},
		[]string{"vendor/missing.min.js"},
	))
	repBad, err := readinessBad.Preflight(t.Context(), proj.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repBad.Ready || repBad.EnvironmentStatus != domain.EnvironmentUnavailable || repBad.Verifier.Status != CheckFail {
		t.Fatalf("expected failed preflight, got %+v", repBad)
	}
	if raw, _ := json.Marshal(repBad); strings.Contains(string(raw), sentinel) || strings.Contains(string(raw), coordHome) {
		t.Fatalf("preflight leaked private paths: %s", raw)
	}

	// 2. Untracked file in working tree MUST NOT satisfy required_paths (verifier runs on raw HEAD snapshot!).
	untrackedPath := filepath.Join(repoDir, "untracked_lib.js")
	if err := os.WriteFile(untrackedPath, []byte("local only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	readinessUntracked := NewProjectReadiness(s, local.Paths{DataDir: dataDir}, "inst", true, makeCfg(
		[]string{"sh"},
		[]string{"untracked_lib.js"},
	))
	repUntracked, err := readinessUntracked.Preflight(t.Context(), proj.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repUntracked.Ready || repUntracked.Verifier.Status != CheckFail {
		t.Fatalf("untracked working-tree file must not pass committed-HEAD preflight, got %+v", repUntracked)
	}
	_ = os.Remove(untrackedPath)

	// 3. Verifier binary located inside projectRoot MUST fail preflight matching runtime isolation.
	inRepoVerifier := writeTestExecScript(t, repoDir, "in_repo_check.sh", "#!/bin/sh\nexit 0\n")
	cfgInRepo := makeCfg([]string{"sh"}, []string{"app.js"})
	cfgInRepo.Projects[proj.ID].DeliveryChecks.Checks["p_js"] = acp.DeliveryCheck{
		Command: []string{inRepoVerifier}, Isolation: acp.DeliveryCheckIsolationExternal,
	}
	readinessInRepo := NewProjectReadiness(s, local.Paths{DataDir: dataDir}, "inst", true, cfgInRepo)
	repInRepo, err := readinessInRepo.Preflight(t.Context(), proj.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repInRepo.Ready || repInRepo.Verifier.Status != CheckFail {
		t.Fatalf("in-repo verifier executable must fail preflight, got %+v", repInRepo)
	}
	_ = os.Remove(inRepoVerifier)

	// 4. Valid tool in TrustedSystemPATH ("sh") + committed repo path ("app.js") -> ready=true!
	readinessGood := NewProjectReadiness(s, local.Paths{DataDir: dataDir}, "inst", true, makeCfg(
		[]string{"sh"},
		[]string{"app.js"},
	))
	repGood, err := readinessGood.Preflight(t.Context(), proj.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !repGood.Ready || repGood.EnvironmentStatus != domain.EnvironmentAvailable || repGood.Verifier.Status != CheckPass || repGood.Verifier.CheckedHeadRevision == "" {
		t.Fatalf("expected passing preflight with checked_head_revision, got %+v", repGood)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("preflight executed sentinel binary!")
	}
}

// Observable failures (Navigator #191, #195):
// - EvaluateTeamSuggestion must detect changed profile/model and set can_reuse_all=false.
// - Follow-up notes overflow must fail explicitly instead of silently dropping owner notes.
func TestNavigatorEdgeCasesTeamChangeAndNotesOverflow(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, nil)
	ws := NewRequestWorkspaces(s, dataDir)

	// Create and close parent request.
	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
		uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "parent"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	_, _ = completeSingleCardRequest(t, s, ws, req.ID, "p.txt", "p\n", nil, nil)

	// 24 distinct owner notes + 1 auto parent verification note = 25 > 24 -> MUST reject explicitly!
	manyNotes := make([]string, domain.MaxFollowUpCarriedNotes)
	for i := range manyNotes {
		manyNotes[i] = "owner note #" + uuid.NewV4().String()
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "follow-up", Actor: domain.RequestOwner, RequestID: req.ID,
	}, uuid.NewV4().String(), store.RequestInput{
		Goal:  "too many notes",
		Notes: manyNotes,
	}); err == nil {
		t.Fatal("expected explicit error when auto parent notes + owner notes exceed cap")
	}

	// EvaluateTeamSuggestion with a changed observed model MUST set can_reuse_all=false.
	rt := newTestCheckRuntime(t, dataDir, proj.ID, map[string]acp.DeliveryCheck{"p1": {Command: []string{"/bin/true"}}})
	readiness := NewProjectReadinessWithRuntime(s, local.Paths{DataDir: dataDir}, "inst", rt)
	sug := readiness.EvaluateTeamSuggestion(t.Context(), proj.ID, &domain.ContinuationTeamSnapshot{
		Coordinator: domain.ContinuationTeamRole{Role: "coordinator", ObservedModel: "old-model-v1"},
		Developer:   domain.ContinuationTeamRole{Role: "developer", ObservedModel: "m1"},
	})
	if sug.CanReuseAll || sug.Coordinator.Available || !slices.Contains(sug.Coordinator.Issues, "observed_model_changed") {
		t.Fatalf("expected changed model to disallow reuse, got %+v", sug)
	}
}

// Observable failures (P2.3 + P1.1xP2.3 + Navigator #189):
//  1. Preview classifies ONLY clean, unused, locally merged worktrees as eligible;
//     refuses ignored files (drafts), dirty/untracked files, unmerged commits, and open requests.
//  2. Execute requires confirm=true + fresh preview_digest (TOCTOU safe under repo lock),
//     deletes ONLY the worktree directory (preserving artel/request/<id> branch),
//     and replays idempotently.
//  3. Follow-up & RequestChain still work on a request whose worktree was cleaned.
func TestWorktreeCleanupPreviewConfirmSafetyAndPostCleanupFollowUp(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	if err := os.WriteFile(filepath.Join(repoDir, ".gitignore"), []byte("*.draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, repoDir, "add", ".gitignore")
	runAcceptanceTestGit(t, repoDir, "commit", "-m", "add gitignore")

	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, nil)
	ws := NewRequestWorkspaces(s, dataDir)

	createReq := func(goal string) string {
		res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
			uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: goal})
		if err != nil {
			t.Fatal(err)
		}
		var r domain.Request
		_ = json.Unmarshal(res.Body, &r)
		return r.ID
	}

	// R1: done, clean, merged into main -> eligible.
	r1 := createReq("merged clean R1")
	sha1, started1 := completeSingleCardRequest(t, s, ws, r1, "r1.txt", "r1\n", nil, nil)
	runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge r1", sha1)

	// R2: done, merged into main, BUT contains an ignored draft file -> MUST BE SKIPPED!
	r2 := createReq("merged ignored draft R2")
	sha2, started2 := completeSingleCardRequest(t, s, ws, r2, "r2.txt", "r2\n", nil, nil)
	runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge r2", sha2)
	if err := os.WriteFile(filepath.Join(started2.Workspace.Path, "secret.draft"), []byte("wip notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// R3: done, clean, NOT merged into main -> MUST BE SKIPPED!
	r3 := createReq("unmerged R3")
	_, _ = completeSingleCardRequest(t, s, ws, r3, "r3.txt", "r3\n", nil, nil)

	// R3b: done, merged into main, BUT has assume-unchanged tracked edit -> MUST BE SKIPPED (#197)!
	r3b := createReq("merged assume-unchanged R3b")
	sha3b, started3b := completeSingleCardRequest(t, s, ws, r3b, "r3b.txt", "r3b\n", nil, nil)
	runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge r3b", sha3b)
	runAcceptanceTestGit(t, started3b.Workspace.Path, "update-index", "--assume-unchanged", "r3b.txt")
	if err := os.WriteFile(filepath.Join(started3b.Workspace.Path, "r3b.txt"), []byte("hidden unsaved edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// R4: in_progress -> MUST BE SKIPPED!
	r4 := createReq("open R4")
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: r4}, uuid.NewV4().String(), store.RequestInput{}); err != nil {
		t.Fatal(err)
	}

	preview, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "main", nil)
	if err != nil {
		t.Fatalf("PreviewWorktreeCleanup: %v", err)
	}
	assertCleanupPreviewSkips(t, preview, r1, r2, r3, r3b, r4)
	assertCleanupTOCTOUAndConfirm(t, repoDir, s, ws, proj.ID, r1, sha1, preview, started1, started2)
}

func writeTestExecScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- private test executable in temp dir
	if err := os.Chmod(p, 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertCleanupPreviewSkips(t *testing.T, preview domain.WorktreeCleanupPreview, r1, r2, r3, r3b, r4 string) {
	t.Helper()
	if preview.EligibleCount != 1 || preview.Eligible[0].RequestID != r1 || preview.SkippedCount != 4 {
		t.Fatalf("unexpected cleanup preview: eligible=%+v skipped=%+v", preview.Eligible, preview.Skipped)
	}
	skipByID := make(map[string][]string, len(preview.Skipped))
	for _, it := range preview.Skipped {
		skipByID[it.RequestID] = it.SkipReasons
	}
	if !slices.Contains(skipByID[r2], "ignored_files_present") {
		t.Fatalf("expected R2 skipped for ignored_files_present, got %+v", skipByID[r2])
	}
	if !slices.Contains(skipByID[r3], "unmerged_commits") {
		t.Fatalf("expected R3 skipped for unmerged_commits, got %+v", skipByID[r3])
	}
	if !slices.Contains(skipByID[r3b], "dirty_worktree") {
		t.Fatalf("expected R3b (assume-unchanged) skipped for dirty_worktree, got %+v", skipByID[r3b])
	}
	if !slices.Contains(skipByID[r4], "request_not_closed") {
		t.Fatalf("expected R4 skipped for request_not_closed, got %+v", skipByID[r4])
	}
}

func assertCleanupTOCTOUAndConfirm(
	t *testing.T,
	repoDir string,
	s *store.Store,
	ws *RequestWorkspaces,
	projectID, r1, sha1 string,
	preview domain.WorktreeCleanupPreview,
	started1, started2 domain.Request,
) {
	t.Helper()
	dirtyFile := filepath.Join(started1.Workspace.Path, "late_draft.txt")
	if err := os.WriteFile(dirtyFile, []byte("unsaved\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, uuid.NewV4().String(), domain.WorktreeCleanupExecuteInput{
		TargetBranch:  "main",
		PreviewDigest: preview.PreviewDigest,
		Confirm:       true,
	}); err == nil {
		t.Fatal("expected stale preview digest conflict after dirty file appeared in R1")
	}
	if _, err := os.Stat(started1.Workspace.Path); err != nil {
		t.Fatalf("R1 worktree must remain intact after rejected stale cleanup: %v", err)
	}
	_ = os.Remove(dirtyFile)

	if _, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, uuid.NewV4().String(), domain.WorktreeCleanupExecuteInput{
		TargetBranch:  "main",
		PreviewDigest: preview.PreviewDigest,
		Confirm:       false,
	}); err == nil {
		t.Fatal("expected confirm=false to be rejected")
	}

	execKey := uuid.NewV4().String()
	execRes, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, execKey, domain.WorktreeCleanupExecuteInput{
		TargetBranch:  "main",
		PreviewDigest: preview.PreviewDigest,
		Confirm:       true,
	})
	if err != nil {
		t.Fatalf("ExecuteWorktreeCleanup: %v", err)
	}
	var cleanOut domain.WorktreeCleanupResult
	if err := json.Unmarshal(execRes.Body, &cleanOut); err != nil {
		t.Fatal(err)
	}
	if cleanOut.CleanedCount != 1 || cleanOut.Cleaned[0].RequestID != r1 || !cleanOut.Cleaned[0].BranchKept {
		t.Fatalf("unexpected cleanup result: %+v", cleanOut)
	}
	if _, err := os.Stat(started1.Workspace.Path); !os.IsNotExist(err) {
		t.Fatalf("expected R1 worktree directory removed, err=%v", err)
	}
	if gotRev := runAcceptanceTestGit(t, repoDir, "rev-parse", "refs/heads/"+started1.Workspace.Branch); gotRev != sha1 {
		t.Fatalf("expected preserved local branch at %s, got %s", sha1, gotRev)
	}
	if _, err := os.Stat(filepath.Join(started2.Workspace.Path, "secret.draft")); err != nil {
		t.Fatalf("R2 ignored draft was lost: %v", err)
	}
	replayRes, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, execKey, domain.WorktreeCleanupExecuteInput{
		TargetBranch:  "main",
		PreviewDigest: preview.PreviewDigest,
		Confirm:       true,
	})
	if err != nil || string(replayRes.Body) != string(execRes.Body) {
		t.Fatalf("cleanup idempotent replay mismatch: err=%v", err)
	}

	assertPostCleanupFollowUp(t, s, ws, r1, sha1)
}

func assertPostCleanupFollowUp(t *testing.T, s *store.Store, ws *RequestWorkspaces, r1, sha1 string) {
	t.Helper()
	fuRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{
		Action: "follow-up", Actor: domain.RequestOwner, RequestID: r1,
	}, uuid.NewV4().String(), store.RequestInput{Goal: "follow-up after R1 worktree cleaned"})
	if err != nil {
		t.Fatalf("follow-up after cleaned parent failed: %v", err)
	}
	var fu domain.FollowUpCreateResult
	_ = json.Unmarshal(fuRes.Body, &fu)
	sha5, started5 := completeSingleCardRequest(t, s, ws, fu.Request.ID, "r5.txt", "r5\n", nil, nil)
	if started5.Workspace.BaseRevision != sha1 {
		t.Fatalf("follow-up after cleanup base=%s, want %s", started5.Workspace.BaseRevision, sha1)
	}
	chain, err := ws.InspectRequestChain(t.Context(), fu.Request.ID, nil)
	if err != nil {
		t.Fatalf("InspectRequestChain after cleanup: %v", err)
	}
	if chain.CombinedDiff == nil || !chain.CombinedDiff.Available || chain.CombinedDiff.HeadRevision != sha5 ||
		!slices.Contains(chain.CombinedDiff.Files, "r1.txt") || !slices.Contains(chain.CombinedDiff.Files, "r5.txt") {
		t.Fatalf("unexpected post-cleanup combined diff: %+v", chain.CombinedDiff)
	}
}

func createTestProjectForChecks(t *testing.T, s *store.Store, repoDir string, reviewMode domain.ReviewMode, checks []domain.AcceptanceCheckSpec) domain.Project {
	t.Helper()
	name := "issue2-p1-p2"
	cmd := Command{
		Action:     CreateProject,
		Name:       &name,
		RootPath:   &repoDir,
		ReviewMode: &reviewMode,
	}
	if len(checks) > 0 {
		cmd.AcceptanceChecks = &checks
	}
	res, err := New(s).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", cmd)
	if err != nil {
		t.Fatal(err)
	}
	var p domain.Project
	if err := json.Unmarshal(res.Body, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestCheckRuntime(t *testing.T, dataDir, projectID string, checks map[string]acp.DeliveryCheck) *ACPRuntime {
	t.Helper()
	var defName string
	for name := range checks {
		if defName == "" || name < defName {
			defName = name
		}
	}
	coordHome := filepath.Join(t.TempDir(), "coord")
	devHome := filepath.Join(t.TempDir(), "dev")
	_ = os.Mkdir(coordHome, 0o700)
	_ = os.Mkdir(devHome, 0o700)
	cfg := acp.Config{
		Artelctl: "/bin/true",
		Projects: map[string]acp.Project{
			projectID: {
				Coordinator: acp.Profile{Command: []string{"/bin/true"}, Home: coordHome, Model: "m1"},
				Developer:   acp.Profile{Command: []string{"/bin/true"}, Home: devHome, Model: "m1"},
				DeliveryChecks: &acp.DeliveryChecksConfig{
					Default:        defName,
					TimeoutSeconds: 10,
					Checks:         checks,
				},
			},
		},
	}
	rt, err := NewACPRuntime(t.Context(), nil, local.Paths{DataDir: dataDir}, "inst", true, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}
