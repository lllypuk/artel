package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func seedAcceptanceCheckRequest(t *testing.T, s *Store, projPolicy, reqChecks []domain.AcceptanceCheckSpec) (string, string, string, string) {
	t.Helper()
	projID := uuid.NewV4().String()
	now := "2026-12-26T12:00:00Z"
	proj := domain.Project{
		ID:               projID,
		Name:             "accept-proj",
		RootPath:         filepath.Join(t.TempDir(), "repo"),
		ReviewMode:       domain.ReviewModeCoordinator,
		AcceptanceChecks: projPolicy,
		Version:          1,
		QueueVersion:     1,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	rawProj, err := json.Marshal(proj)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(),
		"INSERT INTO projects(id,root_path,archived,review_mode,record) VALUES(?,?,0,'coordinator',?)",
		proj.ID, proj.RootPath, string(rawProj)); err != nil {
		t.Fatal(err)
	}

	reqRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID:        proj.ID,
		Goal:             "Local HTML form with JS bundle, real temp DB restart and browser check",
		AcceptanceChecks: reqChecks,
	})
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	var req domain.Request
	if err := json.Unmarshal(reqRes.Body, &req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PinRequestWorkspace(t.Context(), RequestWorkspace{
		RequestID:     req.ID,
		ProjectRoot:   proj.RootPath,
		RepoCommonDir: filepath.Join(proj.RootPath, ".git"),
		BaseRevision:  strings.Repeat("0", 40),
		Branch:        RequestWorkspaceBranchPrefix + req.ID,
		WorktreePath:  filepath.Join(t.TempDir(), "wt"),
		State:         RequestWorkspaceBinding,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRequestWorkspaceReady(t.Context(), req.ID, RequestWorkspaceIdentity{
		WorktreeDev: "1", WorktreeIno: "2", GitFileDev: "3", GitFileIno: "4",
		AdminGitDir: filepath.Join(t.TempDir(), "admin"), AdminMarker: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	cardID, sha1 := startAndAcceptSingleCard(t, s, req.ID)
	return proj.ID, req.ID, cardID, sha1
}

func startAndAcceptSingleCard(t *testing.T, s *Store, reqID string) (string, string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{}); err != nil {
		t.Fatalf("start request: %v", err)
	}
	cardRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Title: "form-card"})
	if err != nil {
		t.Fatalf("add-card: %v", err)
	}
	var card domain.RequestCard
	if err := json.Unmarshal(cardRes.Body, &card); err != nil {
		t.Fatal(err)
	}
	sha1 := strings.Repeat("a", 40)
	for _, step := range []struct {
		actor string
		in    RequestInput
	}{
		{card.ID, RequestInput{State: "development", ExpectedVersion: 1}},
		{card.ID, RequestInput{State: "review", ExpectedVersion: 2, Revision: sha1}},
		{domain.Coordinator, RequestInput{State: "review", ExpectedVersion: 3, ReviewAction: domain.CardReviewActionAccept, Reason: "card looks clean"}},
	} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: step.actor, RequestID: reqID, CardID: card.ID}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	return card.ID, sha1
}

// Observable failure (GitLab issue #2 synthetic repro): all cards accepted and
// --verification non-empty, yet required artifact/integration/browser checks
// are missing/failed/stale -> close must fail closed with zero side effects,
// and succeed once all checks pass on the exact final SHA.
func TestAcceptanceChecksGateBlocksCloseWithoutEvidenceAndAllowsAfterVerifiedPass(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	policy := []domain.AcceptanceCheckSpec{
		{ID: "js_bundle", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "artifact_js"},
		{ID: "db_restart", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "integ_db"},
	}
	extra := append(append([]domain.AcceptanceCheckSpec(nil), policy...), domain.AcceptanceCheckSpec{
		ID: "browser_form", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "browser_e2e",
	})
	projID, reqID, cardID, sha1 := seedAcceptanceCheckRequest(t, s, policy, extra)

	assertBaselineCannotBeWeakened(t, s, projID)
	closeIn := RequestInput{
		Revision:     sha1,
		Verification: "HTTP in-memory test passed; JS bundle missing, real DB and browser untested",
		Summary:      "Form implemented",
	}
	assertRejectedCloseLeavesZeroSideEffects(t, s, reqID, closeIn)
	assertFailedCheckBlocksCloseAndEmitsEvent(t, s, projID, reqID, sha1, closeIn)
	sha2 := reworkCardToNewSHA(t, s, reqID, cardID)
	assertStaleSHA1RejectedAndSHA2PassesCloseOnce(t, s, projID, reqID, sha2)
}

func assertBaselineCannotBeWeakened(t *testing.T, s *Store, projID string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), RequestInput{
		ProjectID: projID,
		Goal:      "attempt to weaken baseline",
		AcceptanceChecks: []domain.AcceptanceCheckSpec{
			{ID: "js_bundle", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "other"},
		},
	}); err == nil || !strings.Contains(err.Error(), "weaken or alter project baseline") {
		t.Fatalf("expected baseline weakening rejection, got %v", err)
	}
}

func assertRejectedCloseLeavesZeroSideEffects(t *testing.T, s *Store, reqID string, closeIn RequestInput) {
	t.Helper()
	if _, err := s.PrepareRequestMutationWithPolicy(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), closeIn, nil); err == nil || !strings.Contains(err.Error(), "required acceptance checks not satisfied") {
		t.Fatalf("planCloseAction must reject missing acceptance checks, got %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), closeIn); err == nil || !strings.Contains(err.Error(), "js_bundle") || !strings.Contains(err.Error(), "db_restart") || !strings.Contains(err.Error(), "browser_form") {
		t.Fatalf("close must reject and name missing checks, got %v", err)
	}
	showRaw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	req := showRaw.(domain.Request)
	if req.State != "in_progress" || req.Result != nil || req.AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks || len(req.AcceptanceChecks) != 3 {
		t.Fatalf("rejected close must leave zero side effects and awaiting_checks, got %+v", req)
	}
	events, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events.Events {
		if ev.Kind == domain.RequestEventRequestCompleted || ev.Kind == domain.RequestEventCardDone {
			t.Fatalf("rejected close emitted forbidden completion event: %+v", ev)
		}
	}
}

func assertFailedCheckBlocksCloseAndEmitsEvent(t *testing.T, s *Store, projID, reqID, sha1 string, closeIn RequestInput) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatalf("run-checks sha1: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Title: "blocked-during-checks"}); err == nil || !strings.Contains(err.Error(), "acceptance checks are in progress") {
		t.Fatalf("expected add-card blocked during active checks, got %v", err)
	}
	zero, one := 0, 1
	for i := 0; i < 3; i++ {
		work, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
		if err != nil || work == nil || work.AcceptanceCheck == nil {
			t.Fatalf("claim check #%d failed: work=%+v err=%v", i, work, err)
		}
		fin := AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok"}
		if work.AcceptanceCheck.Run.CheckID == "browser_form" {
			fin = AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "form submit assertion failed"}
		}
		if _, err := s.FinishAcceptanceCheck(t.Context(), work.AcceptanceCheck, fin); err != nil {
			t.Fatalf("finish check #%d: %v", i, err)
		}
	}
	eventsAfterFail, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID})
	if err != nil {
		t.Fatal(err)
	}
	var sawCheckBlock bool
	for _, ev := range eventsAfterFail.Events {
		if ev.Kind == domain.RequestEventWorkBlocked && ev.BlockSource == domain.RequestBlockSourceAcceptanceCheck && ev.CheckState == string(domain.AcceptanceCheckFailed) {
			sawCheckBlock = true
		}
	}
	if !sawCheckBlock {
		t.Fatalf("expected work_blocked event with block_source=acceptance_check and check_state=failed, got %+v", eventsAfterFail.Events)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), closeIn); err == nil || !strings.Contains(err.Error(), "browser_form") {
		t.Fatalf("close must fail when browser_form failed, got %v", err)
	}
}

func reworkCardToNewSHA(t *testing.T, s *Store, reqID, cardID string) string {
	t.Helper()
	sha2 := strings.Repeat("b", 40)
	for _, step := range []struct {
		actor string
		in    RequestInput
	}{
		{domain.Coordinator, RequestInput{State: "review", ExpectedVersion: 4, ReviewAction: domain.CardReviewActionRework, Reason: "fix browser form"}},
		{cardID, RequestInput{State: "review", ExpectedVersion: 5, ReviewAction: domain.CardReviewActionResubmit, Revision: sha2}},
		{domain.Coordinator, RequestInput{State: "review", ExpectedVersion: 6, ReviewAction: domain.CardReviewActionAccept, Reason: "re-accepted"}},
	} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: step.actor, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	return sha2
}

func assertStaleSHA1RejectedAndSHA2PassesCloseOnce(t *testing.T, s *Store, projID, reqID, sha2 string) {
	t.Helper()
	// Show on sha2 must report awaiting_checks/stale_revision (never checks_passed from sha1!).
	showStale, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if showStale.(domain.Request).AcceptanceStatus != domain.AcceptanceStatusAwaitingChecks {
		t.Fatalf("show after rework to sha2 must report awaiting_checks, got %s", showStale.(domain.Request).AcceptanceStatus)
	}
	closeSHA2 := RequestInput{Revision: sha2, Verification: "all checks verified", Summary: "Form fixed and verified"}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), closeSHA2); err == nil || !strings.Contains(err.Error(), "stale revision") {
		t.Fatalf("close on sha2 must reject stale sha1 check results, got %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha2}); err != nil {
		t.Fatalf("run-checks sha2: %v", err)
	}
	zero := 0
	for i := 0; i < 3; i++ {
		work, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
		if err != nil || work == nil || work.AcceptanceCheck == nil {
			t.Fatalf("claim sha2 check #%d failed: work=%+v err=%v", i, work, err)
		}
		if _, err := s.FinishAcceptanceCheck(t.Context(), work.AcceptanceCheck, AcceptanceCheckFinish{
			State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "verified",
		}); err != nil {
			t.Fatalf("finish sha2 check #%d: %v", i, err)
		}
	}
	closedRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), closeSHA2)
	if err != nil {
		t.Fatalf("close after all verified checks passed failed: %v", err)
	}
	assertClosedAcceptanceResult(t, closedRes.Body, sha2)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), closeSHA2); err == nil {
		t.Fatal("duplicate close must be rejected")
	}
}

func assertClosedAcceptanceResult(t *testing.T, body []byte, wantSHA string) {
	t.Helper()
	var closedReq domain.Request
	if err := json.Unmarshal(body, &closedReq); err != nil {
		t.Fatal(err)
	}
	if closedReq.State != "done" || closedReq.Result == nil || closedReq.Result.CriteriaVersion != 1 || len(closedReq.Result.AcceptanceChecks) != 3 {
		t.Fatalf("unexpected closed request result: %+v", closedReq)
	}
	for _, oc := range closedReq.Result.AcceptanceChecks {
		if oc.Status != string(domain.AcceptanceCheckPassed) || oc.Revision != wantSHA {
			t.Fatalf("expected passed outcome on %s, got %+v", wantSHA, oc)
		}
	}
}

// Observable failure: daemon restart during a running check, late PASS from an
// old claim, superseded attempt on the same SHA, or unauthorized waiver must
// never produce a false close; explicit owner waiver works only for its exact
// (criteria_version, check_id, revision) and is never labeled as passed.
func TestAcceptanceChecksFencingSupersedeRestartAndWaiver(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	checks := []domain.AcceptanceCheckSpec{
		{ID: "artifact_a", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_art"},
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)

	assertRestartInterruptsAndFencesOldClaim(t, s, projID, reqID, sha1)
	assertSupersedeAndExplicitOwnerWaiver(t, s, projID, reqID, sha1)
}

func assertRestartInterruptsAndFencesOldClaim(t *testing.T, s *Store, projID, reqID, sha1 string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	zero := 0
	w1, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || w1 == nil || w1.AcceptanceCheck == nil {
		t.Fatalf("claim check 1: %+v err=%v", w1, err)
	}
	if _, err := s.FinishAcceptanceCheck(t.Context(), w1.AcceptanceCheck, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok"}); err != nil {
		t.Fatal(err)
	}
	w2, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || w2 == nil || w2.AcceptanceCheck == nil {
		t.Fatalf("claim check 2: %+v err=%v", w2, err)
	}
	if err := s.RecoverAcceptanceChecks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.FinishAcceptanceCheck(t.Context(), w2.AcceptanceCheck, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "late pass"}); !errors.Is(err, ErrAcceptanceCheckClaimMismatch) {
		t.Fatalf("late PASS after restart must return ErrAcceptanceCheckClaimMismatch, got %v", err)
	}
	showRaw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if showRaw.(domain.Request).AcceptanceStatus != domain.AcceptanceStatusChecksUnavailable {
		t.Fatalf("expected checks_unavailable after restart interruption, got %+v", showRaw)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.Coordinator, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "agent attempt",
	}); err == nil || !strings.Contains(err.Error(), "outside assignment") {
		t.Fatalf("coordinator waive-check must be forbidden, got %v", err)
	}
}

func assertSupersedeAndExplicitOwnerWaiver(t *testing.T, s *Store, projID, reqID, sha1 string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatalf("owner run-checks attempt 2: %v", err)
	}
	zero, one := 0, 1
	for i := 0; i < 2; i++ {
		w, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
		if err != nil || w == nil || w.AcceptanceCheck == nil {
			t.Fatalf("claim attempt 2 #%d: %+v err=%v", i, w, err)
		}
		fin := AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok"}
		if w.AcceptanceCheck.Run.CheckID == "browser_b" {
			fin = AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "browser unavailable"}
		}
		if _, err := s.FinishAcceptanceCheck(t.Context(), w.AcceptanceCheck, fin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "local-pilot", Reason: "browser runtime verified manually on host",
	}); err != nil {
		t.Fatalf("owner waive-check failed: %v", err)
	}
	showWaived, err := s.ReadRequest(t.Context(), RequestTarget{Action: "show", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if showWaived.(domain.Request).AcceptanceStatus != domain.AcceptanceStatusChecksWaived {
		t.Fatalf("waived check must report checks_waived (never checks_passed), got %s", showWaived.(domain.Request).AcceptanceStatus)
	}
	closedRes, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "artifact_a passed, browser_b waived by owner", Summary: "Closed with explicit owner waiver",
	})
	if err != nil {
		t.Fatalf("close with explicit owner waiver failed: %v", err)
	}
	var closed domain.Request
	if err := json.Unmarshal(closedRes.Body, &closed); err != nil {
		t.Fatal(err)
	}
	var sawWaived bool
	for _, oc := range closed.Result.AcceptanceChecks {
		if oc.CheckID == "browser_b" && oc.Status == "waived" && oc.WaiverID != "" && oc.WaiverScope == "local-pilot" {
			sawWaived = true
		}
	}
	if !sawWaived {
		t.Fatalf("closed result must preserve explicit waived audit record, got %+v", closed.Result.AcceptanceChecks)
	}
}

// Observable failure: requests without assigned criteria must continue closing
// normally without breaking existing projects, and v39 schema must open cleanly.
func TestAcceptanceChecksUnconfiguredRequestsCloseNormally(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	_, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, nil, nil)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "local tests passed", Summary: "Unconfigured request closed cleanly",
	}); err != nil {
		t.Fatalf("request without criteria should close normally: %v", err)
	}
}

// Observable failure: acceptance_check work_blocked notifications must remain
// active until resolved, queued checks in unserviced projects must reconcile to
// unavailable on startup, and active checks must block close regardless of waivers.
func TestAcceptanceChecksNotificationLifecycleAndUnservicedReconcile(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_1", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p1"},
	}
	_, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)

	if _, err := s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: "agterm", SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatalf("bind notifications: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	// Active queued check must block close even if owner records a waiver for the same SHA.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "integ_1"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "tmp", Reason: "waive while queued",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "v", Summary: "s",
	}); err == nil || !strings.Contains(err.Error(), "still in progress") {
		t.Fatalf("active queued check must block close even with waiver, got %v", err)
	}

	// Reconcile unserviced queued check on a second request without waiver -> unavailable + pending notification!
	_, reqUnserv, _, shaU := seedAcceptanceCheckRequest(t, s, checks, nil)
	if _, err := s.PutNotificationBinding(t.Context(), reqUnserv, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: "agterm", SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqUnserv}, uuid.NewV4().String(), RequestInput{Revision: shaU}); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileUnservicedAcceptanceChecks(t.Context(), map[string]bool{}); err != nil {
		t.Fatalf("ReconcileUnservicedAcceptanceChecks: %v", err)
	}
	page, err := s.ListNotifications(t.Context(), NotificationQuery{RequestID: reqUnserv, ActiveOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Notifications) != 1 || page.Notifications[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck || page.Notifications[0].State != domain.NotificationStatePending {
		t.Fatalf("expected active pending acceptance_check work_blocked notification, got %+v", page.Notifications)
	}
}

func runAndFinishTwoChecks(t *testing.T, s *Store, projID, reqID, actor, rev string, finishFor func(checkID string) AcceptanceCheckFinish) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: actor, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: rev}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		w, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
		if err != nil || w == nil || w.AcceptanceCheck == nil {
			t.Fatalf("claim #%d: %+v err=%v", i, w, err)
		}
		if _, err := s.FinishAcceptanceCheck(t.Context(), w.AcceptanceCheck, finishFor(w.AcceptanceCheck.Run.CheckID)); err != nil {
			t.Fatal(err)
		}
	}
}

func assertLateBindingsAndCallbackClaim(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: "agterm", SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	nPage, err := s.ListNotifications(t.Context(), NotificationQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(nPage.Notifications) != 1 || nPage.Notifications[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck || nPage.Notifications[0].Participant != domain.Coordinator {
		t.Fatalf("late notification binding must reconstruct acceptance_check coord block without ACP duplicate, got %+v err=%v", nPage.Notifications, err)
	}
	if _, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	cbPage, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(cbPage.Callbacks) != 1 || cbPage.Callbacks[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck {
		t.Fatalf("late callback binding must reconstruct acceptance_check callback, got %+v err=%v", cbPage.Callbacks, err)
	}
	cb := cbPage.Callbacks[0]
	if _, err := s.ClaimCallback(t.Context(), cb.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cb.Version,
		BindingID:       cb.BindingID,
		ConversationID:  cb.ConversationID,
		ReceiverID:      "dispatcher-1",
	}); err != nil {
		t.Fatalf("ClaimCallback on active acceptance_check callback must succeed, got %v", err)
	}
}

func assertSha1WaiverRejectedOnSha2AndPrivacy(t *testing.T, s *Store, projID, reqID, cardID string) {
	t.Helper()
	zero, one := 0, 1
	sha2 := strings.Repeat("b", 40)
	for _, step := range []struct {
		actor string
		in    RequestInput
	}{
		{domain.Coordinator, RequestInput{State: "review", ExpectedVersion: 4, ReviewAction: "rework", Reason: "fix integ_a"}},
		{cardID, RequestInput{State: "review", ExpectedVersion: 5, ReviewAction: "resubmit", Revision: sha2}},
		{domain.Coordinator, RequestInput{State: "review", ExpectedVersion: 6, ReviewAction: "accept", Reason: "ok sha2"}},
	} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: step.actor, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), step.in); err != nil {
			t.Fatal(err)
		}
	}
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha2, func(checkID string) AcceptanceCheckFinish {
		if checkID == "browser_b" {
			return AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "still failing on sha2"}
		}
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok"}
	})
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha2, Verification: "v", Summary: "s",
	}); err == nil || !strings.Contains(err.Error(), "browser_b") {
		t.Fatalf("waiver on sha1 must NOT satisfy browser_b on sha2, got %v", err)
	}

	card2Res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Title: "second-card"})
	if err != nil {
		t.Fatal(err)
	}
	var card2 domain.RequestCard
	if err := json.Unmarshal(card2Res.Body, &card2); err != nil {
		t.Fatal(err)
	}
	devSnapRaw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "checks", Actor: card2.ID, RequestID: reqID}, RequestQuery{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	devSnap := devSnapRaw.(domain.RequestAcceptanceSnapshot)
	if len(devSnap.Runs) != 1 || devSnap.RunsNextAfter == 0 || !devSnap.Truncated {
		t.Fatalf("expected paginated 1-run snapshot with RunsNextAfter, got runs=%d next=%d trunc=%v", len(devSnap.Runs), devSnap.RunsNextAfter, devSnap.Truncated)
	}
	if len(devSnap.Runs[0].Cards) != 0 {
		t.Fatalf("developer checks read must not expose other developer cards, got %+v", devSnap.Runs[0].Cards)
	}
	if devSnap.Status == domain.AcceptanceStatusChecksPassed {
		t.Fatalf("unready multi-card request must never report checks_passed, got %+v", devSnap)
	}
}

// Observable failure: regressions covering callback claimability & late-binding,
// superseding signals on retry/waiver, mixed waived-infra + failed rework waking,
// waiver rejection on a new SHA, developer card-privacy filtering, pagination,
// and fair-queue rotation.
func TestAcceptanceChecksCallbacksWaiverScopingPrivacyAndQueueFairness(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_int"},
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, cardID, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	one := 1

	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(checkID string) AcceptanceCheckFinish {
		if checkID == "browser_b" {
			return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "bwrap unavailable"}
		}
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "integ failed"}
	})
	var served, lastTurn int64
	if err := s.db.QueryRowContext(t.Context(), "SELECT served, last_turn FROM acp_request_queue WHERE request_id=?", reqID).Scan(&served, &lastTurn); err != nil || served != 1 || lastTurn < 1 {
		t.Fatalf("expected fair-queue cursor advance on acceptance claim, got served=%d lastTurn=%d err=%v", served, lastTurn, err)
	}
	assertLateBindingsAndCallbackClaim(t, s, reqID)

	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "browser checked manually",
	}); err != nil {
		t.Fatal(err)
	}
	var coordPhase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", reqID, domain.Coordinator).Scan(&coordPhase); err != nil || coordPhase == "blocked" {
		t.Fatalf("waiving last infra blocker must unblock coordinator for rework, got phase=%q err=%v", coordPhase, err)
	}
	assertSha1WaiverRejectedOnSha2AndPrivacy(t, s, projID, reqID, cardID)
}

func assertOwnerForeignBlockAdmissionGuards(t *testing.T, s *Store, checks []domain.AcceptanceCheckSpec) {
	t.Helper()
	_, req2, _, sha2 := seedAcceptanceCheckRequest(t, s, checks, nil)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='running' WHERE request_id=? AND participant=?", req2, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: req2}, uuid.NewV4().String(), RequestInput{Revision: sha2}); err == nil || !strings.Contains(err.Error(), "coordinator turn is active") {
		t.Fatalf("owner run-checks must reject running coordinator, got %v", err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE acp_assignments SET phase='blocked' WHERE request_id=? AND participant=?", req2, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: req2}, uuid.NewV4().String(), RequestInput{Revision: sha2}); err == nil || !strings.Contains(err.Error(), "another workflow stage") {
		t.Fatalf("owner run-checks must reject non-acceptance coordinator block, got %v", err)
	}
}

// Observable failure: pre-existing waiver on an unavailable check must not
// block coordinator when only code failures remain; late binding must
// reconstruct non-blocking failures and supersede them on retry; owner
// run-checks must fail closed while coordinator is running or blocked by ACP.
func TestAcceptanceChecksPreWaiverForeignBlockAndExternalClosure(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_int"},
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	one := 1

	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waived before run",
	}); err != nil {
		t.Fatal(err)
	}
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(checkID string) AcceptanceCheckFinish {
		if checkID == "browser_b" {
			return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "browser unavailable"}
		}
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "integ failed"}
	})
	var phase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", reqID, domain.Coordinator).Scan(&phase); err != nil || phase == "blocked" {
		t.Fatalf("pre-waived unavailable check must not block coordinator when only code failure remains, got phase=%q err=%v", phase, err)
	}

	if _, err := s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: "agterm", SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	nPage, err := s.ListNotifications(t.Context(), NotificationQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(nPage.Notifications) != 1 || nPage.Notifications[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck {
		t.Fatalf("late bind must reconstruct non-blocking acceptance_check failure, got %+v err=%v", nPage.Notifications, err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	nAfterRetry, err := s.ListNotifications(t.Context(), NotificationQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(nAfterRetry.Notifications) != 0 {
		t.Fatalf("retrying run-checks must supersede old pending acceptance_check notifications, got %+v err=%v", nAfterRetry.Notifications, err)
	}
	assertOwnerForeignBlockAdmissionGuards(t, s, checks)
}
