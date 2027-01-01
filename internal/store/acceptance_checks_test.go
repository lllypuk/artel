package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
		ProtocolVersion:  domain.RequestProtocolReviewFlow,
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

	// Pass all checks on sha2 and assert checks_passed BEFORE mutating cards,
	// so the subsequent stale-pass assertion starts from a real passing attempt.
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha2, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok sha2"}
	})
	passedSnapRaw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "checks", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{})
	if err != nil || passedSnapRaw.(domain.RequestAcceptanceSnapshot).Status != domain.AcceptanceStatusChecksPassed {
		t.Fatalf("expected checks_passed before card mutation, got %+v err=%v", passedSnapRaw, err)
	}

	card2Res, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Title: "second-card"})
	if err != nil {
		t.Fatal(err)
	}
	var card2 domain.RequestCard
	if err := json.Unmarshal(card2Res.Body, &card2); err != nil {
		t.Fatal(err)
	}
	devSnapRaw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "checks", Actor: card2.ID, RequestID: reqID}, RequestQuery{Limit: 1, WaiversLimit: 1})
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
	// After waiving browser_b while old :blocked callback is still dispatching,
	// a FRESH pending replacement callback with distinct :failed source_id must exist!
	cbAfterWaiver, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, State: domain.CallbackStatePending})
	if err != nil || len(cbAfterWaiver.Callbacks) != 1 || !strings.HasSuffix(cbAfterWaiver.Callbacks[0].SourceID, ":failed") || cbAfterWaiver.Callbacks[0].Participant != "" {
		t.Fatalf("expected fresh pending :failed replacement callback after waiver while old :blocked is dispatching, got %+v err=%v", cbAfterWaiver.Callbacks, err)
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

// Observable failure: when both revmux review and acceptance checks are
// required on the same request, satisfying either gate alone must still reject
// close (HTTP 409) until both pass for the exact revision.
func TestAcceptanceChecksJointRevmuxCloseGate(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_1", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p1"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE projects SET review_mode='revmux' WHERE id=?", projID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET review_required=1 WHERE id=?", reqID); err != nil {
		t.Fatal(err)
	}
	zero := 0

	// 1. Pass acceptance checks ONLY -> close must still fail because revmux review is missing!
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	w, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || w == nil || w.AcceptanceCheck == nil {
		t.Fatalf("claim check: %+v err=%v", w, err)
	}
	if _, err := s.FinishAcceptanceCheck(t.Context(), w.AcceptanceCheck, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "checks passed only", Summary: "should fail without revmux",
	}); err == nil || !strings.Contains(err.Error(), "review") {
		t.Fatalf("close with only checks passed (missing revmux) must fail, got %v", err)
	}

	// 2. Request and pass revmux review -> now BOTH gates are satisfied and close succeeds!
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "request-review", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "verified scenario",
	}); err != nil {
		t.Fatalf("request-review: %v", err)
	}
	rvWork, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || rvWork == nil || rvWork.Review == nil {
		t.Fatalf("claim review: %+v err=%v", rvWork, err)
	}
	if _, err := s.FinishReview(t.Context(), rvWork.Review, ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &zero, GatePassed: true, GatingCount: 0,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2},
	}, 3); err != nil {
		t.Fatalf("FinishReview: %v", err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Revision: sha1, Verification: "both checks and revmux passed", Summary: "done",
	}); err != nil {
		t.Fatalf("close after both gates passed should succeed: %v", err)
	}
}

// Observable failure: hard acceptance-check blocks must materialize block
// reactions (both active and late-bound without ACP misclassification), preserve
// check metadata in ScopedBlockReactionEvents, prevent cross-revision waivers
// from clearing another revision's block, support independent waiver pagination,
// and permit external closure on a current acceptance-check coordinator block.
func assertCrossRevWaiverAndPagination(t *testing.T, s *Store, reqID string) {
	t.Helper()
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Title: "extra"}); err != nil {
		t.Fatal(err)
	}
	shaOther := strings.Repeat("e", 40)
	for _, chkID := range []string{"integ_a", "browser_b"} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: chkID}, uuid.NewV4().String(), RequestInput{
			CriteriaVersion: 1, Revision: shaOther, Scope: "other-sha", Reason: "waive different sha",
		}); err != nil {
			t.Fatal(err)
		}
	}
	var phase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", reqID, domain.Coordinator).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("waiving revision B must NOT release coordinator block on revision A, got phase=%q err=%v", phase, err)
	}
	wPage1Raw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "checks", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{WaiversLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	wPage1 := wPage1Raw.(domain.RequestAcceptanceSnapshot)
	if len(wPage1.Waivers) != 1 || wPage1.WaiversNextAfter == 0 {
		t.Fatalf("expected waiver page 1 with WaiversNextAfter, got waivers=%d next=%d", len(wPage1.Waivers), wPage1.WaiversNextAfter)
	}
	wPage2Raw, err := s.ReadRequest(t.Context(), RequestTarget{Action: "checks", Actor: domain.RequestOwner, RequestID: reqID}, RequestQuery{WaiversAfter: wPage1.WaiversNextAfter, WaiversLimit: 1})
	if err != nil {
		t.Fatal(err)
	}
	wPage2 := wPage2Raw.(domain.RequestAcceptanceSnapshot)
	if len(wPage2.Waivers) != 1 || wPage2.Waivers[0].ID == wPage1.Waivers[0].ID {
		t.Fatalf("expected distinct second waiver page, got page1=%+v page2=%+v", wPage1.Waivers, wPage2.Waivers)
	}
}

func assertScopedAcceptanceBlockContextAndPartialWaiver(t *testing.T, s *Store, reqID, sha1, lateBindingID, verifier2 string, reactions []domain.BlockReaction) string {
	t.Helper()
	evPage, err := s.ScopedBlockReactionEvents(t.Context(), lateBindingID, verifier2, ScopedBlockReactionEventQuery{Limit: 10})
	if err != nil || len(evPage.Events) != 1 || evPage.Events[0].CheckRunID == "" || evPage.Events[0].CheckState != string(domain.AcceptanceCheckUnavailable) {
		t.Fatalf("ScopedBlockReactionEvents must preserve check_run_id and check_state, got %+v err=%v", evPage.Events, err)
	}
	var lateReactionID string
	for _, r := range reactions {
		if r.BindingID == lateBindingID {
			lateReactionID = r.ID
		}
	}
	blockCtx, err := s.GetScopedBlockReactionContext(t.Context(), lateBindingID, verifier2, lateReactionID)
	if err != nil || blockCtx.BlockSource != domain.RequestBlockSourceAcceptanceCheck || blockCtx.CauseCode != domain.BlockCauseAcceptanceCheckUnavailable || blockCtx.AcceptanceCheck == nil || blockCtx.AcceptanceCheck.CheckRunID == "" {
		t.Fatalf("GetScopedBlockReactionContext must return typed acceptance_check context, got %+v err=%v", blockCtx, err)
	}
	ov, err := s.Overview(t.Context(), OverviewQuery{})
	if err != nil || len(ov.Blockers) != 1 || ov.Blockers[0].BlockSource != domain.RequestBlockSourceAcceptanceCheck {
		t.Fatalf("Overview must attribute coordinator block to acceptance_check, got %+v err=%v", ov.Blockers, err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: blockCtx.AcceptanceCheck.CheckID}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "partial", Reason: "waive first unavailable check",
	}); err != nil {
		t.Fatalf("partial waive: %v", err)
	}
	evPageAfterPartial, err := s.ScopedBlockReactionEvents(t.Context(), lateBindingID, verifier2, ScopedBlockReactionEventQuery{Limit: 10})
	if err != nil || len(evPageAfterPartial.Events) != 2 || evPageAfterPartial.Events[1].CheckRunID == evPage.Events[0].CheckRunID {
		t.Fatalf("partial waiver must emit replacement work_blocked event for remaining unwaived run, got %+v err=%v", evPageAfterPartial.Events, err)
	}
	return evPageAfterPartial.Events[1].EventID
}

func TestAcceptanceChecksBlockReactionsExternalClosureAndWaiverCursor(t *testing.T) {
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

	verifier1 := strings.Repeat("1", 64)
	if _, err := s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "triage-1", TokenVerifier: verifier1,
	}); err != nil {
		t.Fatalf("CreateBlockReactionBinding active: %v", err)
	}
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "unavailable"}
	})
	verifier2 := strings.Repeat("2", 64)
	lateRes, err := s.CreateBlockReactionBinding(t.Context(), reqID, uuid.NewV4().String(), CreateBlockReactionBindingInput{
		RecipientID: "triage-2", TokenVerifier: verifier2,
	})
	if err != nil {
		t.Fatalf("CreateBlockReactionBinding late: %v", err)
	}
	var lateBinding domain.BlockReactionBinding
	if err := json.Unmarshal(lateRes.Body, &lateBinding); err != nil {
		t.Fatal(err)
	}
	rPage, err := s.ListBlockReactions(t.Context(), BlockReactionQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(rPage.Reactions) != 2 {
		t.Fatalf("expected 2 acceptance_check block reactions (active + late), got %+v err=%v", rPage.Reactions, err)
	}
	for _, r := range rPage.Reactions {
		if r.BlockSource != domain.RequestBlockSourceAcceptanceCheck || r.Participant != domain.Coordinator {
			t.Fatalf("reaction misclassified (must be acceptance_check/coordinator): %+v", r)
		}
	}
	replacementEvID := assertScopedAcceptanceBlockContextAndPartialWaiver(t, s, reqID, sha1, lateBinding.ID, verifier2, rPage.Reactions)
	assertCrossRevWaiverAndPagination(t, s, reqID)

	if _, err := s.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), RecordExternalCompletionInput{Revision: sha1}); err != nil {
		t.Fatalf("RecordExternalCompletion: %v", err)
	}
	if _, err := s.CloseExternalRequest(t.Context(), reqID, uuid.NewV4().String(), CloseExternalRequestInput{
		Reason: "landed manually", Revision: sha1, BlockEventID: replacementEvID,
	}); err != nil {
		t.Fatalf("CloseExternalRequest against current acceptance_check block must succeed: %v", err)
	}
}

func mustQueryWIPFlowReport(t *testing.T, s *Store, projID string, fromT, toT time.Time, wantBlocked bool) ProjectFlowMetricsReport {
	t.Helper()
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT, List: "wip",
	})
	if err != nil {
		t.Fatalf("ProjectFlowMetrics(%s): %v", toT.Format(time.RFC3339), err)
	}
	if rep.List == nil || len(rep.List.Items) != 1 {
		t.Fatalf("expected 1 WIP item at %s, got %+v", toT.Format(time.RFC3339), rep.List)
	}
	gotBlocked := slices.Contains(rep.List.Items[0].WaitReasons, "blocked")
	if gotBlocked != wantBlocked {
		t.Fatalf("at %s expected blocked=%v, got %v (reasons=%v)", toT.Format(time.RFC3339), wantBlocked, gotBlocked, rep.List.Items[0].WaitReasons)
	}
	return rep
}

// Observable failure (Navigator #136, #147 / bugs+impl-1): resolving a hard
// acceptance_check coordinator block via two sequential partial waivers must
// close the displaced block event E1 at the first waiver (10:02) without
// unblocking the coordinator, close E2 at the second waiver (10:04), and count
// exactly 4m of unknown block wait at 10:15 (never 15m).
func TestAcceptanceChecksFlowMetricsBlockResolutionAsOf(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	tStart := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	now := tStart
	s.SetACPClock(func() time.Time { return now })

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_int"},
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	if _, err := s.db.ExecContext(t.Context(), "UPDATE work_requests SET started_at=? WHERE id=?", tStart.Add(-5*time.Minute).Format(time.RFC3339Nano), reqID); err != nil {
		t.Fatal(err)
	}
	one := 1
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "unavailable"}
	})
	fromT := tStart.Add(-time.Hour)
	toBefore := tStart.Add(time.Minute)
	toBetween := tStart.Add(3 * time.Minute)
	toAfter := tStart.Add(15 * time.Minute)
	snapBefore := mustQueryWIPFlowReport(t, s, projID, fromT, toBefore, true)

	// 10:02: waive representative check integ_a -> E1 resolved at 10:02, E2(browser_b) opens at 10:02.
	now = tStart.Add(2 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "integ_a"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waived A at 10:02",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mustQueryWIPFlowReport(t, s, projID, fromT, toBetween, true)

	// 10:04: waive remaining browser_b -> E2 resolved at 10:04, coordinator released.
	now = tStart.Add(4 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waived B at 10:04",
	}); err != nil {
		t.Fatal(err)
	}
	_ = mustQueryWIPFlowReport(t, s, projID, fromT, toBefore, true)
	_ = mustQueryWIPFlowReport(t, s, projID, fromT, toBetween, true)
	snapAfter := mustQueryWIPFlowReport(t, s, projID, fromT, toAfter, false)

	wantMS := int64(4 * time.Minute / time.Millisecond)
	if snapAfter.Summary.Waits.BlockWaitMS != wantMS || snapAfter.Summary.Waits.HumanResponderWaitMS != 0 || snapAfter.Summary.Waits.UnknownResponderWaitMS != wantMS {
		t.Fatalf("expected 4m unknown block wait and 0 human wait, got %+v", snapAfter.Summary.Waits)
	}
	if snapAfter.SnapshotID == snapBefore.SnapshotID {
		t.Fatalf("snapshot_id must change when acceptance block resolution is recorded")
	}
	if _, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toBefore, AsOf: toBefore, SnapshotID: snapBefore.SnapshotID,
	}); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("reusing pre-waiver SnapshotID on same window must fail stale_snapshot, got %v", err)
	}
}

// Observable failure (bugs+impl-1 / Navigator #141): upgrading a real v38
// database whose block_reactions table uses the old CHECK constraint must keep
// block_reaction_attempts.reaction_id referencing block_reactions (never a
// dropped _v38 table), preserve existing attempts, and allow new attempts.
func TestMigrationV38ToV39PreservesBlockReactionAttemptsForeignKey(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v38-upgrade.sqlite")
	s1, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	projID, reqID, _, _ := seedAcceptanceCheckRequest(t, s1, nil, nil)
	bindingID := uuid.NewV4().String()
	reactionID := uuid.NewV4().String()
	attemptID := uuid.NewV4().String()
	now := "2026-12-26T12:00:00Z"

	// Downgrade block_reactions to exact pre-v39 DDL and user_version=38 with an existing reaction + attempt.
	oldBlockReactionsDDL := strings.ReplaceAll(blockReactionsSchema, "'acp','review','acceptance_check'", "'acp','review'")
	if _, err := s1.db.ExecContext(t.Context(), "PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"DROP TABLE IF EXISTS request_acceptance_block_resolutions",
		"DROP TABLE IF EXISTS request_acceptance_waivers",
		"DROP TABLE IF EXISTS request_acceptance_runs",
		"DROP TABLE IF EXISTS request_acceptance_criteria",
		"DROP TABLE IF EXISTS block_reaction_attempts",
		"DROP TABLE IF EXISTS block_reactions",
		"DROP TABLE IF EXISTS block_reaction_bindings",
		oldBlockReactionsDDL,
		"PRAGMA user_version=38",
	} {
		if _, err := s1.db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatalf("downgrade stmt failed (%s): %v", stmt[:min(40, len(stmt))], err)
		}
	}
	if _, err := s1.db.ExecContext(t.Context(), `INSERT INTO block_reaction_bindings(id,request_id,project_id,recipient_id,verifier,status,version,created_at,updated_at)
 VALUES(?,?,?,?,?,'active',1,?,?)`, bindingID, reqID, projID, "triage-old", strings.Repeat("9", 64), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.db.ExecContext(t.Context(), `INSERT INTO block_reactions(id,request_id,project_id,binding_id,recipient_id,source_id,block_source,participant,state,version,created_at,updated_at)
 VALUES(?,?,?,?,?,'acp:ev1','acp','coordinator','analyzing',1,?,?)`, reactionID, reqID, projID, bindingID, "triage-old", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s1.db.ExecContext(t.Context(), `INSERT INTO block_reaction_attempts(id,reaction_id,binding_id,attempt_number,handler_id,state,started_at)
 VALUES(?,?,?,1,'h1','analyzing',?)`, attemptID, reactionID, bindingID, now); err != nil {
		t.Fatal(err)
	}
	if err := s1.Close(); err != nil {
		t.Fatal(err)
	}

	// Re-open with v39 migration!
	s2, err := Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("Open v38->v39 upgrade failed: %v", err)
	}
	defer func() { _ = s2.Close() }()

	// Verify FK target of block_reaction_attempts is block_reactions (never a dropped temp table).
	rows, err := s2.db.QueryContext(t.Context(), "PRAGMA foreign_key_list(block_reaction_attempts)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var sawReactionsFK bool
	for rows.Next() {
		var id, seq int
		var tbl, from, to, onUpd, onDel, match string
		if err := rows.Scan(&id, &seq, &tbl, &from, &to, &onUpd, &onDel, &match); err != nil {
			t.Fatal(err)
		}
		if from == "reaction_id" {
			if tbl != "block_reactions" {
				t.Fatalf("block_reaction_attempts.reaction_id references broken table %q (expected block_reactions)", tbl)
			}
			sawReactionsFK = true
		}
	}
	if !sawReactionsFK {
		t.Fatal("missing reaction_id FK on block_reaction_attempts after v39 upgrade")
	}
	// Verify existing attempt preserved AND a brand-new attempt can be inserted under foreign_keys=ON.
	var count int
	if err := s2.db.QueryRowContext(t.Context(), "SELECT count(*) FROM block_reaction_attempts WHERE id=?", attemptID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("existing attempt lost after upgrade: count=%d err=%v", count, err)
	}
	if _, err := s2.db.ExecContext(t.Context(), `INSERT INTO block_reaction_attempts(id,reaction_id,binding_id,attempt_number,handler_id,state,started_at)
 VALUES(?,?,?,2,'h2','retryable_failure',?)`, uuid.NewV4().String(), reactionID, bindingID, now); err != nil {
		t.Fatalf("inserting new block_reaction_attempts row after v38->v39 upgrade failed: %v", err)
	}
}

func triggerCoordinatorACPBlock(t *testing.T, s *Store, projID, outcome string) {
	t.Helper()
	a, err := s.ClaimACP(t.Context(), projID)
	if err != nil || a == nil || a.Participant != domain.Coordinator {
		t.Fatalf("ClaimACP coordinator: %+v err=%v", a, err)
	}
	if err := s.StartACPPrompt(t.Context(), a, "sess-"+uuid.NewV4().String(), "coord-prof"); err != nil {
		t.Fatal(err)
	}
	if outcome == "" {
		if err := s.FinishACP(t.Context(), a, ""); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := s.FinishACPWithObservation(t.Context(), a, outcome, ACPTurnFinish{FailureKind: outcome}); err != nil {
		t.Fatal(err)
	}
}

func assertLiveAcceptanceBlockerOverridesStaleACP(t *testing.T, s *Store, checks []domain.AcceptanceCheckSpec, t0 time.Time, setNow func(time.Time)) {
	t.Helper()
	projID2, reqID2, _, sha2 := seedAcceptanceCheckRequest(t, s, checks, nil)
	setNow(t0.Add(5 * time.Minute))
	triggerCoordinatorACPBlock(t, s, projID2, "timeout")
	setNow(t0.Add(6 * time.Minute))
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID2}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "recover and recheck",
	}); err != nil {
		t.Fatal(err)
	}
	one := 1
	setNow(t0.Add(7 * time.Minute))
	runAndFinishTwoChecks(t, s, projID2, reqID2, domain.Coordinator, sha2, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "bwrap missing"}
	})
	setNow(t0.Add(8 * time.Minute))
	repAcc, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID2})
	if err != nil || len(repAcc.Live.Blocked) != 1 {
		t.Fatalf("expected 1 live blocker, got %+v err=%v", repAcc.Live.Blocked, err)
	}
	lb := repAcc.Live.Blocked[0]
	if lb.Blocker.Kind != "acceptance_check_unavailable" || lb.BlockedSince == nil || lb.ElapsedMS == nil || lb.Blocker.Outcome != nil {
		t.Fatalf("live blocker must report acceptance_check_unavailable with timestamp and no stale ACP outcome, got %+v", lb)
	}
	ov, err := s.Overview(t.Context(), OverviewQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var matchedOV bool
	for _, ob := range ov.Blockers {
		if ob.RequestID == reqID2 && ob.BlockedSince != nil && *ob.BlockedSince == *lb.BlockedSince {
			matchedOV = true
		}
	}
	if !matchedOV {
		t.Fatalf("live blocker BlockedSince %v did not match Overview for %s: %+v", *lb.BlockedSince, reqID2, ov.Blockers)
	}
}

// Observable failure (adversarial-1 / Navigator #148):
// 1. After an owner message releases an acceptance block and the coordinator
// hits an unrelated ACP block, waiving A and then B must NEVER emit a
// coordinator acceptance block or release/wake the ACP-blocked coordinator.
// 2. When a coordinator previously had a released ACP timeout and later hits an
// acceptance_check block, RequestMetrics.Live.Blocked must report the active
// acceptance_check kind and timestamp (never the stale ACP timeout).
func TestAcceptanceChecksPartialWaiverNeverHijacksACPBlockAndLiveBlocker(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	t0 := time.Date(2026, 12, 26, 11, 0, 0, 0, time.UTC)
	now := t0
	s.SetACPClock(func() time.Time { return now })

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_int"},
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	one := 1
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "verifier down"}
	})
	now = t0.Add(time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "investigate please",
	}); err != nil {
		t.Fatal(err)
	}
	now = t0.Add(2 * time.Minute)
	triggerCoordinatorACPBlock(t, s, projID, "timeout")

	now = t0.Add(3 * time.Minute)
	for _, cid := range []string{"integ_a", "browser_b"} {
		if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: cid}, uuid.NewV4().String(), RequestInput{
			CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waive " + cid,
		}); err != nil {
			t.Fatalf("waive %s: %v", cid, err)
		}
	}
	var phase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", reqID, domain.Coordinator).Scan(&phase); err != nil || phase != "blocked" {
		t.Fatalf("waivers hijacked unrelated ACP block! phase=%q err=%v", phase, err)
	}
	now = t0.Add(4 * time.Minute)
	repACP, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID})
	if err != nil || len(repACP.Live.Blocked) != 1 || repACP.Live.Blocked[0].Blocker.Kind != "timeout" {
		t.Fatalf("expected live blocker to remain ACP timeout, got %+v err=%v", repACP.Live.Blocked, err)
	}
	assertLiveAcceptanceBlockerOverridesStaleACP(t, s, checks, t0, func(ts time.Time) { now = ts })
}

func runCoordinatorChecksTurn(t *testing.T, s *Store, projID, reqID, sha1, session string, at time.Time, setNow func(time.Time)) {
	t.Helper()
	a, err := s.ClaimACP(t.Context(), projID)
	if err != nil || a == nil || a.Participant != domain.Coordinator {
		t.Fatalf("ClaimACP: %+v err=%v", a, err)
	}
	if err := s.StartACPPrompt(t.Context(), a, session, "coord-prof"); err != nil {
		t.Fatal(err)
	}
	setNow(at)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, Claim: a.Claim, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishACP(t.Context(), a, ""); err != nil {
		t.Fatal(err)
	}
}

func finishSingleClaimedCheck(t *testing.T, s *Store, projID string, fin AcceptanceCheckFinish, at time.Time, setNow func(time.Time)) {
	t.Helper()
	w, err := s.ClaimProjectWork(t.Context(), projID, ProjectWorkClaimOptions{MaxConcurrent: 1})
	if err != nil || w == nil || w.AcceptanceCheck == nil {
		t.Fatalf("ClaimProjectWork check: %+v err=%v", w, err)
	}
	setNow(at)
	if _, err := s.FinishAcceptanceCheck(t.Context(), w.AcceptanceCheck, fin); err != nil {
		t.Fatal(err)
	}
}

func assertCoordinatorQueuedSince(t *testing.T, s *Store, reqID string, wantAt time.Time) {
	t.Helper()
	rep, err := s.RequestMetrics(t.Context(), RequestMetricsQuery{RequestID: reqID})
	if err != nil || len(rep.Live.Queued) != 1 || rep.Live.Queued[0].QueuedSince == nil || rep.Live.Queued[0].ElapsedMS == nil {
		t.Fatalf("expected coordinator QueuedSince and ElapsedMS, got %+v err=%v", rep.Live.Queued, err)
	}
	if *rep.Live.Queued[0].QueuedSince != wantAt.Format(time.RFC3339Nano) {
		t.Fatalf("expected QueuedSince=%s, got %s", wantAt.Format(time.RFC3339Nano), *rep.Live.Queued[0].QueuedSince)
	}
}

// Observable failure (bugs+impl-3): after a coordinator turn calls run-checks
// and finishes, both (a) a passing check completion (even with an addressed
// owner message sent mid-run) and (b) a coordinator-waking waiver must populate
// QueuedSince and ElapsedMS on RequestMetrics.Live.Queued.
func TestAcceptanceChecksCoordinatorQueueTimeSetAfterCompletionAndWaiver(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	t0 := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	now := t0
	setNow := func(ts time.Time) { now = ts }
	s.SetACPClock(func() time.Time { return now })

	checks := []domain.AcceptanceCheckSpec{
		{ID: "art_js", Kind: domain.AcceptanceCheckKindArtifact, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_art"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)

	runCoordinatorChecksTurn(t, s, projID, reqID, sha1, "sess-1", t0.Add(time.Minute), setNow)
	setNow(t0.Add(2 * time.Minute))
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Recipient: domain.Coordinator, Text: "please close once green",
	}); err != nil {
		t.Fatal(err)
	}
	zero, one := 0, 1
	checkDoneAt := t0.Add(3 * time.Minute)
	finishSingleClaimedCheck(t, s, projID, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "ok"}, checkDoneAt, setNow)
	setNow(t0.Add(4 * time.Minute))
	assertCoordinatorQueuedSince(t, s, reqID, checkDoneAt)

	runCoordinatorChecksTurn(t, s, projID, reqID, sha1, "sess-2", t0.Add(5*time.Minute), setNow)
	finishSingleClaimedCheck(t, s, projID, AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "unavailable"}, t0.Add(6*time.Minute), setNow)
	waivedAt := t0.Add(8 * time.Minute)
	setNow(waivedAt)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "art_js"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waived",
	}); err != nil {
		t.Fatal(err)
	}
	setNow(t0.Add(9 * time.Minute))
	assertCoordinatorQueuedSince(t, s, reqID, waivedAt)
}

// Observable failure (bugs+impl-1 / revmux 05): when two ordinary failed checks
// emit a participant-less work_blocked event, the coordinator hits an unrelated
// ACP block, and the owner waives the representative failure (emitting a newer
// participant-less acceptance_check event), owner run-checks MUST still be
// rejected because the coordinator's block is ACP, not acceptance_check.
func TestAcceptanceChecksOwnerRetryRejectedOverACPBlockAfterReworkWaiver(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	t0 := time.Date(2026, 12, 26, 13, 0, 0, 0, time.UTC)
	now := t0
	s.SetACPClock(func() time.Time { return now })

	checks := []domain.AcceptanceCheckSpec{
		{ID: "integ_a", Kind: domain.AcceptanceCheckKindIntegration, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_int"},
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	one := 1
	now = t0.Add(time.Minute)
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "assertion failed"}
	})
	// Turnless path (#156): non-blocking acceptance_check rework notice must not suppress QueuedSince!
	checkDoneAt := now
	now = t0.Add(2 * time.Minute)
	assertCoordinatorQueuedSince(t, s, reqID, checkDoneAt)

	// Coordinator wakes for rework and hits an unrelated ACP timeout block.
	triggerCoordinatorACPBlock(t, s, projID, "timeout")
	// Owner waives representative failure integ_a -> emits a newer participant-less acceptance_check event for browser_b.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "integ_a"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waive first failure",
	}); err != nil {
		t.Fatalf("waive integ_a: %v", err)
	}
	// Owner run-checks must still be rejected while coordinator is blocked by ACP!
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err == nil {
		t.Fatal("owner run-checks must be rejected when coordinator is blocked by ACP even after participant-less rework waiver event")
	}
}

// Observable failure (adversarial-1 / revmux 06): an owner-initiated run-checks
// retry after an ordinary verifier failure (with no owner message, decision, or
// waiver) must count as an intervention (unknown responder, 0 autonomous_accepted)
// and invalidate prior flow SnapshotID, while coordinator-requested runs remain
// autonomous.
func TestAcceptanceChecksOwnerRetryCountsAsFlowInterventionAndInvalidatesSnapshot(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	t0 := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)
	now := t0
	s.SetACPClock(func() time.Time { return now })

	checks := []domain.AcceptanceCheckSpec{
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	one, zero := 1, 0
	now = t0.Add(time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	finishSingleClaimedCheck(t, s, projID, AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "flaky"}, t0.Add(2*time.Minute), func(ts time.Time) { now = ts })

	fromT := t0.Add(-time.Hour)
	toT := t0.Add(time.Hour)
	snapBefore, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Owner explicitly retries run-checks while coordinator is idle; retry passes -> coordinator closes.
	now = t0.Add(3 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.RequestOwner, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatalf("owner run-checks retry: %v", err)
	}
	if _, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT, SnapshotID: snapBefore.SnapshotID,
	}); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("owner run-checks retry must invalidate prior flow SnapshotID, got %v", err)
	}
	finishSingleClaimedCheck(t, s, projID, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "green"}, t0.Add(4*time.Minute), func(ts time.Time) { now = ts })
	now = t0.Add(5 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Summary: "closed after owner retry", Verification: "passed on retry", Revision: sha1,
	}); err != nil {
		t.Fatalf("close: %v", err)
	}
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT,
	})
	if err != nil {
		t.Fatal(err)
	}
	au := rep.Summary.Autonomy
	if au.AutonomousAccepted != 0 || au.AcceptedWithIntervention != 1 || au.RequestsWithUnknownResponder != 1 || au.RequestsWithHuman != 0 {
		t.Fatalf("owner-retried close must count as accepted_with_intervention (unknown responder), got %+v", au)
	}

	// Positive control: coordinator-only run-checks -> pass -> close remains autonomous_accepted!
	projID2, reqID2, _, sha2 := seedAcceptanceCheckRequest(t, s, checks, nil)
	now = t0.Add(6 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID2}, uuid.NewV4().String(), RequestInput{Revision: sha2}); err != nil {
		t.Fatal(err)
	}
	finishSingleClaimedCheck(t, s, projID2, AcceptanceCheckFinish{State: domain.AcceptanceCheckPassed, ExitCode: &zero, Summary: "green"}, t0.Add(7*time.Minute), func(ts time.Time) { now = ts })
	now = t0.Add(8 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID2}, uuid.NewV4().String(), RequestInput{
		Summary: "closed autonomously", Verification: "passed", Revision: sha2,
	}); err != nil {
		t.Fatalf("autonomous close: %v", err)
	}
	rep2, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID2, From: &fromT, To: &toT, AsOf: toT,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Summary.Autonomy.AutonomousAccepted != 1 || rep2.Summary.Autonomy.AcceptedWithIntervention != 0 {
		t.Fatalf("coordinator-only run-checks close must stay autonomous_accepted, got %+v", rep2.Summary.Autonomy)
	}
}

// Observable failure (adversarial-1 / revmux 08): after a participant-less
// check failure on SHA A, reworking and accepting replacement SHA B must
// invalidate SHA A's stale failure signals so ClaimCallback cannot claim A,
// late binding does not recreate A, and waiving on B supersedes A's signals
// without releasing an unrelated coordinator ACP block.
func TestAcceptanceChecksReworkAndWaiverOnNewCandidateInvalidatesStaleFailureSignals(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	checks := []domain.AcceptanceCheckSpec{
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, cardID, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	if _, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	one := 1
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "run-checks", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{Revision: sha1}); err != nil {
		t.Fatal(err)
	}
	finishSingleClaimedCheck(t, s, projID, AcceptanceCheckFinish{
		State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "failed on sha1",
	}, time.Now().UTC(), func(time.Time) {})

	// Rework card to replacement SHA B and accept SHA B.
	sha2 := reworkCardToNewSHA(t, s, reqID, cardID)

	// Late binding after rework to SHA B must NOT recreate a work_blocked signal for stale SHA A.
	if _, err := s.PutNotificationBinding(t.Context(), reqID, uuid.NewV4().String(), PutNotificationBindingInput{
		Client: "agterm", SessionID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	nPage, err := s.ListNotifications(t.Context(), NotificationQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(nPage.Notifications) != 0 {
		t.Fatalf("late notification binding must not recreate stale SHA A failure, got %+v err=%v", nPage.Notifications, err)
	}

	// Before waiver on B: active callbacks and late notifications must already be empty,
	// ClaimCallback on stale A must be rejected, and full history must preserve A as superseded.
	cbActiveBefore, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(cbActiveBefore.Callbacks) != 0 {
		t.Fatalf("expected 0 active callbacks after rework to sha2, got %+v err=%v", cbActiveBefore.Callbacks, err)
	}
	cbHistory, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID})
	if err != nil || len(cbHistory.Callbacks) != 1 || cbHistory.Callbacks[0].State != domain.CallbackStateSuperseded || cbHistory.Callbacks[0].SupersededReason != "acceptance_checks_superseded" {
		t.Fatalf("expected preserved superseded callback history for sha1, got %+v err=%v", cbHistory.Callbacks, err)
	}
	cb := cbHistory.Callbacks[0]
	_, claimErr := s.ClaimCallback(t.Context(), cb.ID, uuid.NewV4().String(), ClaimCallbackInput{
		ExpectedVersion: cb.Version,
		BindingID:       cb.BindingID,
		ConversationID:  cb.ConversationID,
		ReceiverID:      "dispatcher-1",
	})
	var claimDomErr *domain.Error
	if !errors.As(claimErr, &claimDomErr) || claimDomErr.Code != "conflict" {
		t.Fatalf("ClaimCallback on superseded SHA A failure must return conflict, got %v", claimErr)
	}

	// Owner waives on replacement SHA B -> still 0 active callbacks/notifications, history preserved.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha2, Scope: "pilot", Reason: "waived on sha2",
	}); err != nil {
		t.Fatalf("waive on sha2: %v", err)
	}
	cbAfter, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(cbAfter.Callbacks) != 0 {
		t.Fatalf("waiver on sha2 must leave 0 active callbacks for stale sha1, got %+v err=%v", cbAfter.Callbacks, err)
	}
}

// Observable failure (Navigator #169): when two ordinary checks fail on SHA A
// and rework has started (no ready candidate yet, ActiveOnly already empty),
// partially waiving one check on stale SHA A must NOT emit a second
// work_blocked event or re-materialize pending signals for the other check.
func TestAcceptanceChecksPartialWaiverDuringReworkDoesNotEmitStaleSignal(t *testing.T) {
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
	if _, err := s.PutCallbackBinding(t.Context(), reqID, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	one := 1
	runAndFinishTwoChecks(t, s, projID, reqID, domain.Coordinator, sha1, func(_ string) AcceptanceCheckFinish {
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "failed on sha1"}
	})
	// Start rework on the card -> no ready candidate, stale participant-less signals superseded.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID, CardID: cardID}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: 4, ReviewAction: domain.CardReviewActionRework, Reason: "fix failures",
	}); err != nil {
		t.Fatalf("move rework: %v", err)
	}
	evBefore, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	// Waive integ_a on stale SHA A while rework is in progress.
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "integ_a"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "waive stale integ_a during rework",
	}); err != nil {
		t.Fatalf("partial waive during rework: %v", err)
	}
	cbActive, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID, ActiveOnly: true})
	if err != nil || len(cbActive.Callbacks) != 0 {
		t.Fatalf("partial waiver during rework must keep ActiveOnly empty, got %+v err=%v", cbActive.Callbacks, err)
	}
	evAfter, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(evAfter.Events) != len(evBefore.Events) {
		t.Fatalf("partial waiver during rework must not emit a second work_blocked event: before=%d after=%d", len(evBefore.Events), len(evAfter.Events))
	}
	assertMixedReworkWaiverDoesNotEmitStaleSignal(t, s, checks)
}

func assertMixedReworkWaiverDoesNotEmitStaleSignal(t *testing.T, s *Store, checks []domain.AcceptanceCheckSpec) {
	t.Helper()
	one := 1
	projID2, reqID2, cardID2, sha2 := seedAcceptanceCheckRequest(t, s, checks, nil)
	if _, err := s.PutCallbackBinding(t.Context(), reqID2, uuid.NewV4().String(), PutCallbackBindingInput{
		Client: domain.CallbackClientCodex, ConversationID: uuid.NewV4().String(),
	}); err != nil {
		t.Fatal(err)
	}
	runAndFinishTwoChecks(t, s, projID2, reqID2, domain.Coordinator, sha2, func(checkID string) AcceptanceCheckFinish {
		if checkID == "integ_a" {
			return AcceptanceCheckFinish{State: domain.AcceptanceCheckUnavailable, ExitCode: &one, Summary: "down"}
		}
		return AcceptanceCheckFinish{State: domain.AcceptanceCheckFailed, ExitCode: &one, Summary: "failed"}
	})
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "move", Actor: domain.Coordinator, RequestID: reqID2, CardID: cardID2}, uuid.NewV4().String(), RequestInput{
		State: "review", ExpectedVersion: 4, ReviewAction: domain.CardReviewActionRework, Reason: "manual rework",
	}); err != nil {
		t.Fatalf("manual rework: %v", err)
	}
	ev2Before, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID2, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID2, CheckID: "integ_a"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha2, Scope: "pilot", Reason: "waive unavailable x during manual rework",
	}); err != nil {
		t.Fatalf("waive unavailable x: %v", err)
	}
	var phase string
	if err := s.db.QueryRowContext(t.Context(), "SELECT phase FROM acp_assignments WHERE request_id=? AND participant=?", reqID2, domain.Coordinator).Scan(&phase); err != nil || phase != "idle" {
		t.Fatalf("waiving unavailable x must still release coordinator hard block, got phase=%q err=%v", phase, err)
	}
	cb2Active, err := s.ListCallbacks(t.Context(), CallbackQuery{RequestID: reqID2, ActiveOnly: true})
	if err != nil || len(cb2Active.Callbacks) != 0 {
		t.Fatalf("mixed rework waiver must keep ActiveOnly empty, got %+v err=%v", cb2Active.Callbacks, err)
	}
	ev2After, err := s.RequestEvents(t.Context(), RequestEventQuery{RequestID: reqID2, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(ev2After.Events) != len(ev2Before.Events) {
		t.Fatalf("mixed rework waiver must not emit stale participant-less event for y: before=%d after=%d", len(ev2Before.Events), len(ev2After.Events))
	}
}

// Observable failure (adversarial-2 / revmux 05): a linked request whose
// required check is satisfied only by an owner waiver (with no owner message,
// decision, or participant-scoped block) must be classified by flow metrics as
// accepted_with_intervention (unknown responder, 0 autonomous_accepted) and
// recording the waiver must invalidate the prior flow SnapshotID.
func TestAcceptanceChecksWaiverCountsAsFlowInterventionAndInvalidatesSnapshot(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	t0 := time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC)
	now := t0
	s.SetACPClock(func() time.Time { return now })

	checks := []domain.AcceptanceCheckSpec{
		{ID: "browser_b", Kind: domain.AcceptanceCheckKindBrowser, Source: domain.AcceptanceCheckSourceTrustedVerifier, Profile: "p_br"},
	}
	projID, reqID, _, sha1 := seedAcceptanceCheckRequest(t, s, checks, nil)
	fromT := t0.Add(-time.Hour)
	toT := t0.Add(time.Hour)
	snapBefore, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT,
	})
	if err != nil {
		t.Fatal(err)
	}

	now = t0.Add(2 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "waive-check", Actor: domain.RequestOwner, RequestID: reqID, CheckID: "browser_b"}, uuid.NewV4().String(), RequestInput{
		CriteriaVersion: 1, Revision: sha1, Scope: "pilot", Reason: "pre-waive without run",
	}); err != nil {
		t.Fatalf("waive: %v", err)
	}
	if _, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT, SnapshotID: snapBefore.SnapshotID,
	}); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("waiver must invalidate prior flow SnapshotID, got %v", err)
	}

	now = t0.Add(4 * time.Minute)
	if _, err := s.MutateRequest(t.Context(), RequestTarget{Action: "close", Actor: domain.Coordinator, RequestID: reqID}, uuid.NewV4().String(), RequestInput{
		Summary: "closed with waiver", Verification: "waived", Revision: sha1,
	}); err != nil {
		t.Fatalf("close after waiver: %v", err)
	}
	rep, err := s.ProjectFlowMetrics(t.Context(), ProjectFlowMetricsQuery{
		ProjectID: projID, From: &fromT, To: &toT, AsOf: toT,
	})
	if err != nil {
		t.Fatal(err)
	}
	au := rep.Summary.Autonomy
	if au.AutonomousAccepted != 0 || au.AcceptedWithIntervention != 1 || au.RequestsWithUnknownResponder != 1 || au.RequestsWithHuman != 0 {
		t.Fatalf("waived close must count as accepted_with_intervention (unknown responder), got %+v", au)
	}
}
