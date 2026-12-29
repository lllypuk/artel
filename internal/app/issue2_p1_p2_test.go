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
	assertPostCleanupDiffPatchScopes(t, ws, r1, sha1, fu.Request.ID, sha5)
}

func assertPostCleanupDiffPatchScopes(t *testing.T, ws *RequestWorkspaces, r1, sha1, fuID, sha5 string) {
	t.Helper()
	// 1. Inspect R1 directly AFTER its linked worktree directory was removed on disk!
	r1Patch, err := ws.InspectRequestDiffPatch(t.Context(), r1, "local")
	if err != nil || !r1Patch.Available || r1Patch.HeadRevision != sha1 || !strings.Contains(r1Patch.Patch, "r1.txt") {
		t.Fatalf("post-cleanup direct R1 patch failed: %+v err=%v", r1Patch, err)
	}
	// 2. Inspect follow-up R5 for both local (r5 only) and chain (r1 + r5) scopes.
	localPatch, err := ws.InspectRequestDiffPatch(t.Context(), fuID, "local")
	if err != nil || !localPatch.Available || localPatch.BaseRevision != sha1 || localPatch.HeadRevision != sha5 ||
		!strings.Contains(localPatch.Patch, "r5.txt") || strings.Contains(localPatch.Patch, "r1.txt") {
		t.Fatalf("unexpected post-cleanup local patch: %+v err=%v", localPatch, err)
	}
	chainPatch, err := ws.InspectRequestDiffPatch(t.Context(), fuID, "chain")
	if err != nil || !chainPatch.Available || chainPatch.BaseRevision == sha1 || chainPatch.HeadRevision != sha5 ||
		!strings.Contains(chainPatch.Patch, "r1.txt") || !strings.Contains(chainPatch.Patch, "r5.txt") {
		t.Fatalf("unexpected post-cleanup chain patch: %+v err=%v", chainPatch, err)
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

// Observable failures (revmux 01 [8], [11]):
//   - Preflight must fail when a verifier profile is configured and broken even
//     if the project has no baseline acceptance_checks.
//   - Preflight must fail when required_paths points at a committed dangling symlink.
func TestPreflightConfiguredVerifierAndDanglingSymlink(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	if err := os.Symlink("nonexistent-target.js", filepath.Join(repoDir, "dangling.js")); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, repoDir, "add", "dangling.js")
	runAcceptanceTestGit(t, repoDir, "commit", "-m", "add dangling symlink")

	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	// Project with NO baseline acceptance_checks.
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, nil)

	verifierDir := t.TempDir()
	agentDir := t.TempDir()
	goodVerifier := writeTestExecScript(t, verifierDir, "ok-verifier", "#!/bin/sh\nexit 0\n")
	fakeAgent := writeTestExecScript(t, agentDir, "fake-agent", "#!/bin/sh\nexit 0\n")
	coordHome := filepath.Join(t.TempDir(), "coord-home")
	devHome := filepath.Join(t.TempDir(), "dev-home")
	_ = os.Mkdir(coordHome, 0o700)
	_ = os.Mkdir(devHome, 0o700)

	makeReadiness := func(check acp.DeliveryCheck) *ProjectReadiness {
		return NewProjectReadiness(s, local.Paths{DataDir: dataDir}, "inst", true, acp.Config{
			Artelctl: fakeAgent,
			Projects: map[string]acp.Project{
				proj.ID: {
					Coordinator: acp.Profile{Command: []string{fakeAgent}, Home: coordHome, Model: "m1"},
					Developer:   acp.Profile{Command: []string{fakeAgent}, Home: devHome, Model: "m1"},
					DeliveryChecks: &acp.DeliveryChecksConfig{
						Default:        "p_opt",
						TimeoutSeconds: 10,
						Checks:         map[string]acp.DeliveryCheck{"p_opt": check},
					},
				},
			},
		})
	}

	// [8]: Configured verifier with missing tool fails preflight even with zero baseline checks.
	repBroken, err := makeReadiness(acp.DeliveryCheck{
		Command:       []string{goodVerifier},
		Isolation:     acp.DeliveryCheckIsolationExternal,
		RequiredTools: []string{"missing-verifier-tool-xyz"},
	}).Preflight(t.Context(), proj.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repBroken.Ready || repBroken.EnvironmentStatus != domain.EnvironmentUnavailable || repBroken.Verifier.Status != CheckFail {
		t.Fatalf("broken configured verifier must fail preflight even without baseline checks: %+v", repBroken)
	}

	// [11] & revmux 04 [0]: Committed dangling symlink MUST fail preflight even when required_paths is EMPTY!
	repDangling, err := makeReadiness(acp.DeliveryCheck{
		Command:   []string{goodVerifier},
		Isolation: acp.DeliveryCheckIsolationExternal,
	}).Preflight(t.Context(), proj.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if repDangling.Ready || repDangling.Verifier.Status != CheckFail {
		t.Fatalf("dangling committed symlink must fail preflight even without required_paths: %+v", repDangling)
	}
}

// Observable failures (revmux 01 [19], [20], [21], [22], [23]):
//   - Open decision blocks check readiness (not_ready_for_checks).
//   - Interrupted acceptance check maps to environment_unavailable (not checks_failed).
//   - Updating project baseline check profile does NOT block follow-up creation.
//   - Project root drift rejects follow-up creation.
//   - Delivery group creation rejects cleaned worktree members.
func TestRevmux01ProgressFollowUpAndDeliveryGroupHardening(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	otherRepoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, []domain.AcceptanceCheckSpec{
		{ID: "chk_a", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_v1"},
	})
	rt := newTestCheckRuntime(t, dataDir, proj.ID, map[string]acp.DeliveryCheck{
		"p_v1": {Command: []string{"/bin/true"}},
		"p_v2": {Command: []string{"/bin/true"}},
	})
	ws := NewRequestWorkspacesWithRuntime(s, dataDir, rt)

	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
		uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "revmux01 hardening"})
	if err != nil {
		t.Fatal(err)
	}
	var created domain.Request
	_ = json.Unmarshal(res.Body, &created)
	cardID, headSHA := startAndAcceptSingleTestCard(t, ws, created.ID)

	// [19] & [20]: Open decision blocks check readiness; interrupted check maps to environment_unavailable.
	assertProgressDecisionAndInterrupted(t, s, ws, proj.ID, created.ID, cardID, headSHA)

	// Waive check and close parent request.
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: created.ID, CheckID: "chk_a"},
		uuid.NewV4().String(), store.RequestInput{CriteriaVersion: 1, Revision: headSHA, Scope: "pilot", Reason: "manual"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: created.ID},
		uuid.NewV4().String(), store.RequestInput{Revision: headSHA, Verification: "ok", Summary: "done", CardVersions: []string{cardID + "@4"}}); err != nil {
		t.Fatal(err)
	}

	// [21], [22], [23]: Baseline update, cleaned delivery group rejection, and project root drift.
	assertFollowUpBaselineDriftAndDeliveryGroup(t, s, ws, proj, repoDir, otherRepoDir, created.ID, headSHA)
}

func assertProgressDecisionAndInterrupted(t *testing.T, s *store.Store, ws *RequestWorkspaces, projID, reqID, cardID, headSHA string) {
	t.Helper()
	decRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "ask", Actor: domain.Coordinator, RequestID: reqID},
		uuid.NewV4().String(), store.RequestInput{Question: "confirm?", Scope: "pilot", Options: []string{"yes", "no"}, Recommendation: "yes"})
	if err != nil {
		t.Fatal(err)
	}
	var dec domain.RequestDecision
	_ = json.Unmarshal(decRes.Body, &dec)
	vBlocked, err := s.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if p := vBlocked.(domain.Request).Progress; p == nil || p.VerificationReadiness != domain.VerificationNotReadyForChecks {
		t.Fatalf("open decision must yield not_ready_for_checks, got %+v", p)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "answer", Actor: domain.RequestOwner, RequestID: reqID, DecisionID: dec.ID},
		uuid.NewV4().String(), store.RequestInput{Choice: "yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID},
		uuid.NewV4().String(), store.RequestInput{Revision: headSHA, CardVersions: []string{cardID + "@4"}}); err != nil {
		t.Fatal(err)
	}
	work, err := s.ClaimProjectWork(t.Context(), projID, store.ProjectWorkClaimOptions{})
	if err != nil || work == nil || work.AcceptanceCheck == nil {
		t.Fatalf("claim check: %v %v", work, err)
	}
	if _, err := s.FinishAcceptanceCheck(t.Context(), work.AcceptanceCheck, store.AcceptanceCheckFinish{
		State: domain.AcceptanceCheckInterrupted, Summary: "daemon restarted mid-check",
	}); err != nil {
		t.Fatal(err)
	}
	vInt, _ := s.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if p := vInt.(domain.Request).Progress; p == nil || p.VerificationReadiness != domain.VerificationEnvUnavailable || p.ResultReadiness != domain.ResultEnvUnavailable {
		t.Fatalf("interrupted check must yield environment_unavailable, got %+v", p)
	}
}

func assertFollowUpBaselineDriftAndDeliveryGroup(t *testing.T, s *store.Store, ws *RequestWorkspaces, proj domain.Project, repoDir, otherRepoDir, reqID, headSHA string) {
	t.Helper()
	updatedChecks := []domain.AcceptanceCheckSpec{
		{ID: "chk_a", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_v2"},
	}
	if _, err := New(s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+proj.ID, Command{
		Action: EditProject, ProjectID: proj.ID, ExpectedVersion: proj.Version, AcceptanceChecks: &updatedChecks,
	}); err != nil {
		t.Fatal(err)
	}
	fuRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqID},
		uuid.NewV4().String(), store.RequestInput{Goal: "follow-up after baseline profile update"})
	if err != nil {
		t.Fatalf("follow-up must survive baseline profile update: %v", err)
	}
	var fu domain.FollowUpCreateResult
	_ = json.Unmarshal(fuRes.Body, &fu)
	if fu.Request.AcceptanceCriteria == nil || len(fu.Request.AcceptanceCriteria.Checks) != 1 || fu.Request.AcceptanceCriteria.Checks[0].Profile != "p_v2" {
		t.Fatalf("expected updated baseline profile p_v2 on follow-up, got %+v", fu.Request.AcceptanceCriteria)
	}
	runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge parent", headSHA)
	prev, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "main", nil)
	if err != nil || prev.EligibleCount != 1 {
		t.Fatalf("preview: %v %+v", err, prev)
	}
	if _, err := ws.ExecuteWorktreeCleanup(t.Context(), proj.ID, uuid.NewV4().String(), domain.WorktreeCleanupExecuteInput{
		TargetBranch: "main", PreviewDigest: prev.PreviewDigest, Confirm: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDeliveryGroup(t.Context(), uuid.NewV4().String(), store.CreateDeliveryGroupInput{
		Actor:         domain.RequestOwner,
		ProjectID:     proj.ID,
		SelectionKind: domain.DeliveryGroupSelectionRequestList,
		TargetBranch:  "main",
		Members:       []domain.DeliveryGroupMemberSpec{{RequestID: reqID}},
	}); err == nil {
		t.Fatal("delivery group must reject cleaned request workspace")
	}
	if _, err := New(s).Execute(t.Context(), uuid.NewV4().String(), "PATCH", "/v1/projects/"+proj.ID, Command{
		Action: EditProject, ProjectID: proj.ID, ExpectedVersion: proj.Version + 1, RootPath: &otherRepoDir,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "follow-up", Actor: domain.RequestOwner, RequestID: reqID},
		uuid.NewV4().String(), store.RequestInput{Goal: "follow-up after root drift"}); err == nil {
		t.Fatal("expected follow-up rejected after project root_path drifted")
	}
}

// Observable failures (revmux 01 [9], [10]):
//   - Crash while workspace is in 'cleaning' before delete recovers back to 'ready'.
//   - Crash after RemoveCleanedWorktreeFenced + FinishWorktreeCleanup (before
//     SaveWorktreeCleanupReceipt) resumes from durable intent on same-key retry
//     and replays 200 OK instead of 409 stale-preview.
func TestWorktreeCleanupCrashRecoveryAndIntentResume(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, nil)
	ws := NewRequestWorkspaces(s, dataDir)

	// 1. Create and merge two closed requests R1 and R2.
	mkMerged := func(name string) (string, string, domain.Request) {
		res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
			uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: name})
		if err != nil {
			t.Fatal(err)
		}
		var r domain.Request
		_ = json.Unmarshal(res.Body, &r)
		sha, started := completeSingleCardRequest(t, s, ws, r.ID, name+".txt", name+"\n", nil, nil)
		runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge "+name, sha)
		return r.ID, sha, started
	}
	r1, _, _ := mkMerged("crash_intact")
	r2, sha2, _ := mkMerged("crash_post_delete")

	// Case A: simulate crash while R1 is in 'cleaning' with intact checkout on disk.
	ws1, ok, err := s.RequestWorkspace(t.Context(), r1)
	if err != nil || !ok {
		t.Fatalf("load ws1: %v %v", ok, err)
	}
	if err := s.BeginWorktreeCleanup(t.Context(), proj.ID, r1, uuid.NewV4().String(), ws1); err != nil {
		t.Fatal(err)
	}
	if err := ws.RecoverInterruptedWorktreeCleanups(t.Context()); err != nil {
		t.Fatal(err)
	}
	ws1After, _, _ := s.RequestWorkspace(t.Context(), r1)
	if ws1After.State != store.RequestWorkspaceReady {
		t.Fatalf("expected intact cleaning workspace rolled back to ready, got %s", ws1After.State)
	}

	// [24]: Symbolic target ref refs/heads/sym -> refs/heads/main MUST be rejected!
	runAcceptanceTestGit(t, repoDir, "symbolic-ref", "refs/heads/sym", "refs/heads/main")
	if _, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "sym", []string{r1}); err == nil {
		t.Fatal("expected symbolic target ref refs/heads/sym to be rejected")
	}

	// Case B ([4], [23]): simulate crash AFTER checkout removal, BEFORE AdminGitDir removal & receipt save for R2!
	assertPartialDeleteRecoveryAndResume(t, s, ws, proj.ID, r2, sha2)

	// Case C ([3]): Overlapping intent A saved before B cleaned R1 -> retrying A MUST NOT take credit for B's removal!
	assertOverlappingCleanupIntentDoesNotTakeCredit(t, s, ws, proj.ID, r1)
}

func assertPartialDeleteRecoveryAndResume(t *testing.T, s *store.Store, ws *RequestWorkspaces, projectID, reqID, sha string) {
	t.Helper()
	prev, err := ws.PreviewWorktreeCleanup(t.Context(), projectID, "main", []string{reqID})
	if err != nil || prev.EligibleCount != 1 {
		t.Fatalf("preview r2: %v %+v", err, prev)
	}
	execKey := uuid.NewV4().String()
	in := domain.WorktreeCleanupExecuteInput{
		TargetBranch:  "main",
		PreviewDigest: prev.PreviewDigest,
		Confirm:       true,
		RequestIDs:    []string{reqID},
	}
	payloadHash, err := hashCleanupExecuteInput(projectID, in)
	if err != nil {
		t.Fatal(err)
	}
	itemsJSON, _ := json.Marshal([]cleanupIntentItem{{RequestID: reqID, ResultRevision: sha, Item: prev.Eligible[0]}})
	if err := s.SaveWorktreeCleanupIntent(t.Context(), store.WorktreeCleanupIntent{
		ProjectID: projectID, Key: execKey, PayloadHash: payloadHash,
		TargetBranch: "main", TargetRevision: prev.TargetRevision,
		PreviewDigest: prev.PreviewDigest, ItemsJSON: string(itemsJSON),
	}); err != nil {
		t.Fatal(err)
	}
	ws2, _, _ := s.RequestWorkspace(t.Context(), reqID)
	if err := s.BeginWorktreeCleanup(t.Context(), projectID, reqID, execKey, ws2); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(ws2.WorktreePath); err != nil {
		t.Fatal(err)
	}
	if err := ws.RecoverInterruptedWorktreeCleanups(t.Context()); err != nil {
		t.Fatal(err)
	}
	ws2Rec, _, _ := s.RequestWorkspace(t.Context(), reqID)
	if ws2Rec.State != store.RequestWorkspaceCleaned {
		t.Fatalf("expected partial-delete cleaning workspace finished to cleaned on startup recovery, got %s", ws2Rec.State)
	}
	if _, statErr := os.Lstat(ws2.Identity.AdminGitDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected leftover admin git dir removed on startup recovery, err=%v", statErr)
	}
	res, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, execKey, in)
	if err != nil {
		t.Fatalf("same-key retry after crash before receipt failed: %v", err)
	}
	var out domain.WorktreeCleanupResult
	if err := json.Unmarshal(res.Body, &out); err != nil || out.CleanedCount != 1 || out.Cleaned[0].RequestID != reqID {
		t.Fatalf("unexpected resumed cleanup receipt: %s (%v)", res.Body, err)
	}
}

func assertOverlappingCleanupIntentDoesNotTakeCredit(t *testing.T, s *store.Store, ws *RequestWorkspaces, projectID, reqID string) {
	t.Helper()
	prev1, err := ws.PreviewWorktreeCleanup(t.Context(), projectID, "main", []string{reqID})
	if err != nil || prev1.EligibleCount != 1 {
		t.Fatalf("preview r1: %v %+v", err, prev1)
	}
	keyA := uuid.NewV4().String()
	inA := domain.WorktreeCleanupExecuteInput{TargetBranch: "main", PreviewDigest: prev1.PreviewDigest, Confirm: true, RequestIDs: []string{reqID}}
	hashA, _ := hashCleanupExecuteInput(projectID, inA)
	itemsA, _ := json.Marshal([]cleanupIntentItem{{RequestID: reqID, ResultRevision: prev1.Eligible[0].ResultRevision, Item: prev1.Eligible[0]}})
	if err := s.SaveWorktreeCleanupIntent(t.Context(), store.WorktreeCleanupIntent{
		ProjectID: projectID, Key: keyA, PayloadHash: hashA,
		TargetBranch: "main", TargetRevision: prev1.TargetRevision,
		PreviewDigest: prev1.PreviewDigest, ItemsJSON: string(itemsA),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, uuid.NewV4().String(), inA); err != nil {
		t.Fatalf("cleanup B failed: %v", err)
	}
	resA, err := ws.ExecuteWorktreeCleanup(t.Context(), projectID, keyA, inA)
	if err != nil {
		t.Fatalf("retry A failed: %v", err)
	}
	var outA domain.WorktreeCleanupResult
	if err := json.Unmarshal(resA.Body, &outA); err != nil || outA.CleanedCount != 0 || outA.SkippedCount != 1 ||
		!slices.Contains(outA.Skipped[0].SkipReasons, "already_cleaned_by_other_operation") {
		t.Fatalf("intent A must not take credit for cleanup B: %s (%v)", resA.Body, err)
	}
}

// Observable failures (revmux 03 [21], [23], [25]):
//   - Active index.lock in worktree admin dir blocks cleanup preview & execution.
//   - Recovery refuses to delete a relocated worktree's admin dir (git worktree move).
//   - Recovery finishes an already-emptied admin dir left after marker-last unlink.
func TestRevmux03CleanupIndexLockMovedWorktreeAndEmptyAdminDir(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, nil)
	ws := NewRequestWorkspaces(s, dataDir)

	mkMerged := func(name string) (string, string) {
		res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
			uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: name})
		if err != nil {
			t.Fatal(err)
		}
		var r domain.Request
		_ = json.Unmarshal(res.Body, &r)
		sha, _ := completeSingleCardRequest(t, s, ws, r.ID, name+".txt", name+"\n", nil, nil)
		runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge "+name, sha)
		return r.ID, sha
	}
	rMoved, _ := mkMerged("moved_wt")
	rEmpty, shaEmpty := mkMerged("empty_admin")

	// [25]: Active index.lock skips cleanup with git_operation_in_progress.
	wsMoved, _, _ := s.RequestWorkspace(t.Context(), rMoved)
	idxLock := filepath.Join(wsMoved.Identity.AdminGitDir, "index.lock")
	if err := os.WriteFile(idxLock, []byte("lock"), 0o600); err != nil {
		t.Fatal(err)
	}
	prevLocked, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "main", []string{rMoved})
	if err != nil || prevLocked.EligibleCount != 0 || !slices.Contains(prevLocked.Skipped[0].SkipReasons, "git_operation_in_progress") {
		t.Fatalf("expected index.lock to block cleanup preview, got %+v (%v)", prevLocked, err)
	}
	_ = os.Remove(idxLock)

	// [23]: Relocated worktree (gitdir backpointer moved) MUST NOT have its admin dir deleted on recovery!
	if err := s.BeginWorktreeCleanup(t.Context(), proj.ID, rMoved, uuid.NewV4().String(), wsMoved); err != nil {
		t.Fatal(err)
	}
	movedDest := filepath.Join(t.TempDir(), "relocated-wt")
	runAcceptanceTestGit(t, repoDir, "worktree", "move", wsMoved.WorktreePath, movedDest)
	if err := ws.RecoverInterruptedWorktreeCleanups(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(wsMoved.Identity.AdminGitDir); statErr != nil {
		t.Fatalf("recovery deleted relocated worktree admin dir: %v", statErr)
	}
	wsMovedAfter, _, _ := s.RequestWorkspace(t.Context(), rMoved)
	if wsMovedAfter.State == store.RequestWorkspaceCleaned {
		t.Fatal("relocated worktree must not be marked cleaned")
	}

	// [21]: Crash after marker-last unlink leaves an empty admin dir -> recovery removes it & finishes to cleaned.
	prevEmpty, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "main", []string{rEmpty})
	if err != nil || prevEmpty.EligibleCount != 1 {
		t.Fatalf("preview empty: %v %+v", err, prevEmpty)
	}
	keyEmpty := uuid.NewV4().String()
	inEmpty := domain.WorktreeCleanupExecuteInput{TargetBranch: "main", PreviewDigest: prevEmpty.PreviewDigest, Confirm: true, RequestIDs: []string{rEmpty}}
	hashEmpty, _ := hashCleanupExecuteInput(proj.ID, inEmpty)
	itemsEmpty, _ := json.Marshal([]cleanupIntentItem{{RequestID: rEmpty, ResultRevision: shaEmpty, Item: prevEmpty.Eligible[0]}})
	if err := s.SaveWorktreeCleanupIntent(t.Context(), store.WorktreeCleanupIntent{
		ProjectID: proj.ID, Key: keyEmpty, PayloadHash: hashEmpty,
		TargetBranch: "main", TargetRevision: prevEmpty.TargetRevision,
		PreviewDigest: prevEmpty.PreviewDigest, ItemsJSON: string(itemsEmpty),
	}); err != nil {
		t.Fatal(err)
	}
	wsEmpty, _, _ := s.RequestWorkspace(t.Context(), rEmpty)
	if err := s.BeginWorktreeCleanup(t.Context(), proj.ID, rEmpty, keyEmpty, wsEmpty); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(wsEmpty.WorktreePath)
	_ = os.RemoveAll(wsEmpty.Identity.AdminGitDir)
	if err := os.Mkdir(wsEmpty.Identity.AdminGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ws.RecoverInterruptedWorktreeCleanups(t.Context()); err != nil {
		t.Fatal(err)
	}
	wsEmptyAfter, _, _ := s.RequestWorkspace(t.Context(), rEmpty)
	if wsEmptyAfter.State != store.RequestWorkspaceCleaned {
		t.Fatalf("expected empty-admin-dir workspace finished to cleaned, got %s", wsEmptyAfter.State)
	}

	// revmux 04 [2]: Crash after creating Artel cleanup sentinel locks before .deleting rename
	// must clean up ONLY Artel's locks on recovery and return cleanly to 'ready'.
	rStagedLock, _ := mkMerged("staged_lock_crash")
	assertStagedSentinelLocksCleanedOnRecovery(t, s, ws, proj.ID, rStagedLock)
}

func assertStagedSentinelLocksCleanedOnRecovery(t *testing.T, s *store.Store, ws *RequestWorkspaces, projectID, reqID string) {
	t.Helper()
	wsSL, _, _ := s.RequestWorkspace(t.Context(), reqID)
	if err := s.BeginWorktreeCleanup(t.Context(), projectID, reqID, uuid.NewV4().String(), wsSL); err != nil {
		t.Fatal(err)
	}
	qDir := filepath.Join(filepath.Dir(wsSL.WorktreePath), ".cleanup-quarantine")
	if err := os.MkdirAll(qDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(wsSL.WorktreePath, filepath.Join(qDir, reqID+"-nonce.staged")); err != nil {
		t.Fatal(err)
	}
	sentinel := []byte("artel-cleanup-lock:" + wsSL.Identity.AdminMarker + "\n")
	if err := os.WriteFile(filepath.Join(wsSL.Identity.AdminGitDir, "index.lock"), sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsSL.Identity.AdminGitDir, "HEAD.lock"), sentinel, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ws.RecoverInterruptedWorktreeCleanups(t.Context()); err != nil {
		t.Fatal(err)
	}
	wsSLAfter, _, _ := s.RequestWorkspace(t.Context(), reqID)
	if wsSLAfter.State != store.RequestWorkspaceReady {
		t.Fatalf("expected staged-lock crash rolled back to ready, got %s", wsSLAfter.State)
	}
	for _, lf := range []string{"index.lock", "HEAD.lock"} {
		if _, statErr := os.Lstat(filepath.Join(wsSL.Identity.AdminGitDir, lf)); !os.IsNotExist(statErr) {
			t.Fatalf("expected Artel cleanup lock %s removed on recovery, err=%v", lf, statErr)
		}
	}
}

// Observable failures (revmux 05 [1] & revmux 04 [1]):
//   - Two accepted cards at A and descendant B (bound branch at B) with checks
//     waived on A (non-tip) MUST NOT report ready_to_close.
//   - When checks are waived on verified integrated tip B, ReadRequest(show)
//     and ReadRequest(checks?revision=B) MUST report checks_waived=1,
//     checks_satisfied, and ready_to_close.
func TestMultiCardWaiverOnlyProgressUsesGitVerifiedBoundBranchTip(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, []domain.AcceptanceCheckSpec{
		{ID: "chk_a", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p1"},
	})
	ws := NewRequestWorkspaces(s, dataDir)

	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
		uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "multi-card waiver tip"})
	if err != nil {
		t.Fatal(err)
	}
	var created domain.Request
	_ = json.Unmarshal(res.Body, &created)
	startRes, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: created.ID},
		uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	var started domain.Request
	_ = json.Unmarshal(startRes.Body, &started)

	acceptCard := func(title, file string) string {
		cr, _ := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: created.ID},
			uuid.NewV4().String(), store.RequestInput{Title: title})
		var c domain.RequestCard
		_ = json.Unmarshal(cr.Body, &c)
		_, _ = ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: c.ID, RequestID: created.ID, CardID: c.ID},
			uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: 1})
		_ = os.WriteFile(filepath.Join(started.Workspace.Path, file), []byte(file+"\n"), 0o600)
		runAcceptanceTestGit(t, started.Workspace.Path, "add", file)
		runAcceptanceTestGit(t, started.Workspace.Path, "commit", "-m", file)
		sha := runAcceptanceTestGit(t, started.Workspace.Path, "rev-parse", "HEAD")
		_, _ = ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: c.ID, RequestID: created.ID, CardID: c.ID},
			uuid.NewV4().String(), store.RequestInput{State: "review", ExpectedVersion: 2, Revision: sha})
		_, _ = ws.MutateRequest(t.Context(), store.RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: created.ID, CardID: c.ID},
			uuid.NewV4().String(), store.RequestInput{State: "review", ReviewAction: domain.CardReviewActionAccept, ExpectedVersion: 3, Reason: "ok"})
		return sha
	}
	shaA := acceptCard("card A", "card_a.txt")
	shaB := acceptCard("card B", "card_b.txt")

	// Waive against older non-tip A: MUST NOT report ready_to_close, AND with no
	// ACP verifier runtime configured, Progress MUST report environment_unavailable (revmux 08 [0])!
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: created.ID, CheckID: "chk_a"},
		uuid.NewV4().String(), store.RequestInput{CriteriaVersion: 1, Revision: shaA, Scope: "pilot", Reason: "old"}); err != nil {
		t.Fatal(err)
	}
	rawOld, err := ws.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: created.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawOld.(domain.Request).Progress; p == nil ||
		p.VerificationReadiness != domain.VerificationEnvUnavailable ||
		p.EnvironmentStatus != domain.EnvironmentUnavailable ||
		p.ResultReadiness != domain.ResultEnvUnavailable ||
		p.ChecksWaived != 0 {
		t.Fatalf("without verifier worker, unsatisfied checks at tip B must report environment_unavailable, got %+v", p)
	}

	// Waive against Git-verified integrated tip B: even without a verifier worker,
	// already-waived checks MUST still report checks_satisfied & ready_to_close!
	if _, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: created.ID, CheckID: "chk_a"},
		uuid.NewV4().String(), store.RequestInput{CriteriaVersion: 1, Revision: shaB, Scope: "pilot", Reason: "tip"}); err != nil {
		t.Fatal(err)
	}
	rawTip, err := ws.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: created.ID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawTip.(domain.Request).Progress; p == nil || p.ChecksWaived != 1 || p.VerificationReadiness != domain.VerificationChecksSatisfied || p.ResultReadiness != domain.ResultReadyToClose {
		t.Fatalf("expected show progress ready_to_close for waived verified tip B, got %+v", p)
	}
	rawChecks, err := ws.ReadRequest(t.Context(), store.RequestTarget{Action: "checks", Actor: domain.RequestOwner, RequestID: created.ID}, store.RequestQuery{Revision: shaB})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawChecks.(domain.RequestAcceptanceSnapshot).Progress; p == nil || p.ChecksWaived != 1 || p.ResultReadiness != domain.ResultReadyToClose {
		t.Fatalf("expected checks?revision=B progress ready_to_close, got %+v", p)
	}

	// revmux 06 [1]: Adding an integration commit C on the bound branch without
	// updating cards MUST invalidate stale close readiness for B!
	assertAdvancingBranchDropsStaleCloseReadiness(t, ws, created.ID, started.Workspace.Path)
}

func assertAdvancingBranchDropsStaleCloseReadiness(t *testing.T, ws *RequestWorkspaces, reqID, wtPath string) {
	t.Helper()
	_ = os.WriteFile(filepath.Join(wtPath, "integ_c.txt"), []byte("c\n"), 0o600)
	runAcceptanceTestGit(t, wtPath, "add", "integ_c.txt")
	runAcceptanceTestGit(t, wtPath, "commit", "-m", "integ C")
	shaC := runAcceptanceTestGit(t, wtPath, "rev-parse", "HEAD")
	rawMoved, err := ws.ReadRequest(t.Context(), store.RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawMoved.(domain.Request).Progress; p == nil || p.ResultReadiness == domain.ResultReadyToClose || p.ChecksWaived != 0 {
		t.Fatalf("advancing bound branch to C must drop stale ready_to_close for B, got %+v", p)
	}
	rawChecksC, err := ws.ReadRequest(t.Context(), store.RequestTarget{Action: "checks", Actor: domain.RequestOwner, RequestID: reqID}, store.RequestQuery{Revision: shaC})
	if err != nil {
		t.Fatal(err)
	}
	if p := rawChecksC.(domain.RequestAcceptanceSnapshot).Progress; p == nil || p.ResultReadiness == domain.ResultReadyToClose {
		t.Fatalf("checks?revision=C must not claim ready_to_close before C is verified/waived, got %+v", p)
	}
}

// Observable failure (revmux 06 [2]): a nested .git repository initialized
// inside a tracked subdirectory is invisible to git status, so cleanup MUST
// detect and refuse it (nested_git_repository) instead of deleting its history.
func TestWorktreeCleanupRefusesNestedGitRepoInTrackedSubdir(t *testing.T) {
	repoDir, _ := initAcceptanceCheckGitRepo(t)
	if err := os.MkdirAll(filepath.Join(repoDir, "vendor", "lib"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "vendor", "lib", "pkg.js"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runAcceptanceTestGit(t, repoDir, "add", "vendor/lib/pkg.js")
	runAcceptanceTestGit(t, repoDir, "commit", "-m", "add vendor lib")

	dataDir := filepath.Join(t.TempDir(), "data")
	s := openIssue2TestStore(t, dataDir)
	proj := createTestProjectForChecks(t, s, repoDir, domain.ReviewModeCoordinator, nil)
	ws := NewRequestWorkspaces(s, dataDir)

	res, err := ws.MutateRequest(t.Context(), store.RequestTarget{Action: "create", Actor: domain.RequestOwner},
		uuid.NewV4().String(), store.RequestInput{ProjectID: proj.ID, Goal: "nested git check"})
	if err != nil {
		t.Fatal(err)
	}
	var req domain.Request
	_ = json.Unmarshal(res.Body, &req)
	sha, started := completeSingleCardRequest(t, s, ws, req.ID, "ok.txt", "ok\n", nil, nil)
	runAcceptanceTestGit(t, repoDir, "merge", "--no-ff", "-m", "merge nested", sha)

	// Initialize an independent nested git repo inside tracked vendor/lib/!
	nestedDir := filepath.Join(started.Workspace.Path, "vendor", "lib")
	runAcceptanceTestGit(t, nestedDir, "init", "-b", "nested-local")
	runAcceptanceTestGit(t, nestedDir, "add", "pkg.js")
	runAcceptanceTestGit(t, nestedDir, "commit", "-m", "nested history")

	prev, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "main", []string{req.ID})
	if err != nil {
		t.Fatal(err)
	}
	if prev.EligibleCount != 0 || prev.SkippedCount != 1 || !slices.Contains(prev.Skipped[0].SkipReasons, "nested_git_repository") {
		t.Fatalf("expected nested_git_repository skip, got %+v", prev)
	}
	// Remove nested .git and add retained admin 'modules' dir (revmux 07 [1]): MUST skip with retained_submodule_repository!
	_ = os.RemoveAll(filepath.Join(nestedDir, ".git"))
	wsRec, _, _ := s.RequestWorkspace(t.Context(), req.ID)
	if err := os.MkdirAll(filepath.Join(wsRec.Identity.AdminGitDir, "modules", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	prevMod, err := ws.PreviewWorktreeCleanup(t.Context(), proj.ID, "main", []string{req.ID})
	if err != nil {
		t.Fatal(err)
	}
	if prevMod.EligibleCount != 0 || prevMod.SkippedCount != 1 || !slices.Contains(prevMod.Skipped[0].SkipReasons, "retained_submodule_repository") {
		t.Fatalf("expected retained_submodule_repository skip, got %+v", prevMod)
	}
}
