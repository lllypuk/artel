package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type executorSwitchFixture struct {
	db      *store.Store
	ws      *RequestWorkspaces
	rt      *ACPRuntime
	projID  string
	repoDir string
	coordP  acp.Profile
	devA    acp.Profile
	devB    acp.Profile
	devC    acp.Profile
}

func setupExecutorSwitchFixture(t *testing.T) executorSwitchFixture {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	homesDir := filepath.Join(root, "homes")
	for _, dir := range []string{dataDir, homesDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(ctx, filepath.Join(dataDir, "artel.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repoDir, _, _ := setupTwoCommitRepoForPinTest(t)
	projName := "exec-switch-proj"
	projRes, err := New(db).Execute(ctx, uuid.NewV4().String(), "POST", "/v1/projects", Command{
		Action: CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	makeProf := func(name, model string) acp.Profile {
		h := filepath.Join(homesDir, name)
		if err := os.Mkdir(h, 0o700); err != nil {
			t.Fatal(err)
		}
		return acp.Profile{Command: []string{"/bin/echo", name}, Home: h, Model: model}
	}
	coordP := makeProf("coord-1", "model-coord")
	devA := makeProf("dev-a", "model-a")
	devB := makeProf("dev-b", "model-b")
	devC := makeProf("dev-c", "model-c")

	cfg := acp.Config{
		Artelctl: "/bin/true",
		Profiles: map[string]acp.Profile{"coord-1": coordP, "dev-a": devA, "dev-b": devB, "dev-c": devC},
	}
	if _, err := db.CreateProjectACPBinding(ctx, store.Mutation{
		Key: uuid.NewV4().String(), Method: "POST", Path: "/v1/projects/attach",
		Hash: "0000000000000000000000000000000000000000000000000000000000000000",
	}, domain.ProjectACPBinding{
		ProjectID:             proj.ID,
		CanonicalRoot:         repoDir,
		RepoCommonDir:         filepath.Join(repoDir, ".git"),
		ObjectFormat:          "sha1",
		Coordinator:           domain.ProfileRef{Name: "coord-1", Version: coordP.Version()},
		Developer:             domain.ProfileRef{Name: "dev-a", Version: devA.Version()},
		MaxConcurrentRequests: 2,
	}); err != nil {
		t.Fatalf("bind project: %v", err)
	}
	instance, err := db.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewACPRuntime(ctx, db, local.Paths{DataDir: dataDir}, instance, true, cfg, nil)
	if err != nil {
		t.Fatalf("NewACPRuntime: %v", err)
	}
	ws := NewRequestWorkspacesWithRuntime(db, dataDir, rt)
	return executorSwitchFixture{
		db: db, ws: ws, rt: rt, projID: proj.ID, repoDir: repoDir,
		coordP: coordP, devA: devA, devB: devB, devC: devC,
	}
}

func startRequestWithCards(t *testing.T, f executorSwitchFixture, goal string, titles ...string) (domain.Request, []domain.RequestCard) {
	t.Helper()
	ctx := t.Context()
	resC, err := f.ws.MutateRequest(ctx, store.RequestTarget{Action: "create", Actor: domain.RequestOwner}, uuid.NewV4().String(), store.RequestInput{
		ProjectID: f.projID, Goal: goal, ProtocolVersion: domain.RequestProtocolReviewFlow,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := decodeRequestResult(t, resC)
	resS, err := f.ws.MutateRequest(ctx, store.RequestTarget{Action: "start", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	started := decodeRequestResult(t, resS)
	var cards []domain.RequestCard
	for _, title := range titles {
		resCard, err := f.ws.MutateRequest(ctx, store.RequestTarget{Action: "add-card", Actor: domain.Coordinator, RequestID: req.ID}, uuid.NewV4().String(), store.RequestInput{Title: title})
		if err != nil {
			t.Fatal(err)
		}
		var card domain.RequestCard
		if err := json.Unmarshal(resCard.Body, &card); err != nil {
			t.Fatal(err)
		}
		cards = append(cards, card)
	}
	return started, cards
}

func claimWithRuntime(t *testing.T, f executorSwitchFixture) (*store.ClaimedProjectWork, *ACPRuntimeSnapshot, acp.Project) {
	t.Helper()
	snap := f.rt.Snapshot()
	proj, ok := loadedProjectFromSnapshot(snap, f.projID)
	if !ok {
		t.Fatalf("project %s not loaded in runtime snapshot", f.projID)
	}
	opts := buildProjectClaimOptions(snap, f.projID, proj)
	opts.VerifyRepoSnapshot = false
	work, err := f.db.ClaimProjectWork(t.Context(), f.projID, opts)
	if err != nil {
		t.Fatalf("ClaimProjectWork: %v", err)
	}
	return work, snap, proj
}

func latestACPBlockEventID(t *testing.T, db *store.Store, reqID, participant string) string {
	t.Helper()
	page, err := db.RequestEvents(t.Context(), store.RequestEventQuery{RequestID: reqID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(page.Events) - 1; i >= 0; i-- {
		ev := page.Events[i]
		if ev.Kind == domain.RequestEventWorkBlocked && ev.Participant == participant && ev.BlockSource == domain.RequestBlockSourceACP {
			return ev.EventID
		}
	}
	t.Fatalf("no ACP work_blocked event found for req=%s participant=%s", reqID, participant)
	return ""
}

func runCoordHandoffTurn(t *testing.T, f executorSwitchFixture, wantReqID string, recipients ...string) {
	t.Helper()
	ctx := t.Context()
	w, _, _ := claimWithRuntime(t, f)
	if w == nil || w.Assignment == nil || w.Assignment.RequestID != wantReqID || w.Assignment.Participant != domain.Coordinator {
		t.Fatalf("expected coordinator claim for %s, got %+v", wantReqID, w)
	}
	if err := f.db.StartACPPrompt(ctx, w.Assignment, "sess-coord-"+wantReqID, w.Assignment.ClaimedProfileKey); err != nil {
		t.Fatal(err)
	}
	for _, r := range recipients {
		if _, err := f.ws.MutateRequest(ctx, store.RequestTarget{
			Action: "message", Actor: domain.Coordinator, RequestID: wantReqID, Claim: w.Assignment.Claim,
		}, uuid.NewV4().String(), store.RequestInput{Recipient: r, Text: "implement"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.FinishACP(ctx, w.Assignment, ""); err != nil {
		t.Fatal(err)
	}
}

func completeTurnWithMessage(t *testing.T, f executorSwitchFixture, a *store.ACPAssignment, session, recipient, text string) {
	t.Helper()
	ctx := t.Context()
	if err := f.db.StartACPPrompt(ctx, a, session, a.ClaimedProfileKey); err != nil {
		t.Fatal(err)
	}
	if _, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "message", Actor: a.Participant, RequestID: a.RequestID, Claim: a.Claim,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: recipient, Text: text}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishACP(ctx, a, ""); err != nil {
		t.Fatal(err)
	}
}

func switchExecutorForTest(t *testing.T, f executorSwitchFixture, reqID, key string, in domain.SwitchExecutorInput) store.Result {
	t.Helper()
	res, err := f.db.SwitchRequestExecutor(t.Context(), store.RequestTarget{
		Action: "switch-executor", Actor: domain.RequestOwner, RequestID: reqID,
	}, key, in, func() (store.SwitchExecutorResolvedProfile, error) {
		return ResolveSwitchExecutorProfile(f.rt, in.Profile, in.Version)
	})
	if err != nil {
		t.Fatalf("SwitchRequestExecutor(%+v): %v", in, err)
	}
	return res
}

func assertResolvedModel(t *testing.T, snap *ACPRuntimeSnapshot, proj acp.Project, a *store.ACPAssignment, wantModel, wantName string, wantAttempt int64) {
	t.Helper()
	prof, err := resolveClaimedProfileForDispatch(snap, proj, a)
	if err != nil {
		t.Fatalf("resolveClaimedProfileForDispatch(%s): %v", a.Participant, err)
	}
	if prof.Model != wantModel || a.AttemptNo != wantAttempt || (wantName != "" && a.ClaimedProfileName != wantName) {
		t.Fatalf("%s resolved=%+v assign=(%s,attempt=%d) want model=%s name=%s attempt=%d", a.Participant, prof, a.ClaimedProfileName, a.AttemptNo, wantModel, wantName, wantAttempt)
	}
}

func runPreSwitchDevTurns(t *testing.T, f executorSwitchFixture, reqA, reqB domain.Request, cardA1, cardA2, cardB1 domain.RequestCard) {
	t.Helper()
	var gotA1, gotA2 bool
	for !gotA1 || !gotA2 {
		w, snap, proj := claimWithRuntime(t, f)
		if w == nil || w.Assignment == nil {
			t.Fatalf("expected claim while gotA1=%v gotA2=%v", gotA1, gotA2)
		}
		a := w.Assignment
		switch a.Participant {
		case cardA1.ID:
			gotA1 = true
			assertResolvedModel(t, snap, proj, a, "model-c", "dev-c", 2)
			completeTurnWithMessage(t, f, a, "sess-cardA1-keep", domain.Coordinator, "cardA1 checkpoint")
		case domain.Coordinator:
			targetCard := cardA2.ID
			if a.RequestID == reqB.ID {
				targetCard = cardB1.ID
			}
			completeTurnWithMessage(t, f, a, "sess-coord-handoff", targetCard, "proceed")
		case cardA2.ID:
			gotA2 = true
			assertResolvedModel(t, snap, proj, a, "model-a", "dev-a", 1)
			if err := f.db.StartACPPrompt(t.Context(), a, "sess-cardA2-old", a.ClaimedProfileKey); err != nil {
				t.Fatal(err)
			}
			if err := f.db.FinishACPWithObservation(t.Context(), a, "adapter crashed", store.ACPTurnFinish{FailureKind: "rpc_error"}); err != nil {
				t.Fatal(err)
			}
		case cardB1.ID:
			assertResolvedModel(t, snap, proj, a, "model-a", "dev-a", 1)
			completeTurnWithMessage(t, f, a, "sess-cardB1", domain.Coordinator, "cardB1 checkpoint")
		default:
			t.Fatalf("unexpected participant %s", a.Participant)
		}
	}
}

func verifyPostSwitchClaims(t *testing.T, f executorSwitchFixture, reqA, reqB domain.Request, cardA1, cardA2, cardB1 domain.RequestCard) {
	t.Helper()
	var sawA2, sawB1 bool
	for !sawA2 || !sawB1 {
		w, snap, proj := claimWithRuntime(t, f)
		if w == nil || w.Assignment == nil {
			t.Fatalf("expected claim for cardA2 or cardB1 (sawA2=%v sawB1=%v)", sawA2, sawB1)
		}
		a := w.Assignment
		switch a.Participant {
		case cardA2.ID:
			sawA2 = true
			reqWS, hasWS, wsErr := f.db.RequestWorkspace(t.Context(), reqA.ID)
			if wsErr != nil || !hasWS || reqWS.WorktreePath != reqA.Workspace.Path {
				t.Fatalf("reqA worktree changed after switch: got=%q want=%q err=%v", reqWS.WorktreePath, reqA.Workspace.Path, wsErr)
			}
			assertResolvedModel(t, snap, proj, a, "model-b", "dev-b", 3)
			if a.Session != "" || a.Workspace != f.repoDir {
				t.Fatalf("cardA2 after switch mismatch: sess=%q ws=%q", a.Session, a.Workspace)
			}
			completeTurnWithMessage(t, f, a, "sess-cardA2-new", domain.Coordinator, "cardA2 resumed on dev-b")
		case cardB1.ID:
			sawB1 = true
			assertResolvedModel(t, snap, proj, a, "model-a", "dev-a", 1)
			completeTurnWithMessage(t, f, a, "sess-cardB1-post", domain.Coordinator, "cardB1 still dev-a")
		case domain.Coordinator:
			target := cardA1.ID
			if a.RequestID == reqB.ID {
				target = cardB1.ID
			}
			completeTurnWithMessage(t, f, a, "sess-coord-drain", target, "ack")
		case cardA1.ID:
			assertResolvedModel(t, snap, proj, a, "model-c", "dev-c", 2)
			if a.Session != "sess-cardA1-keep" {
				t.Fatalf("cardA1 session clobbered by role switch: sess=%q", a.Session)
			}
			completeTurnWithMessage(t, f, a, "sess-cardA1-keep", domain.Coordinator, "cardA1 still dev-c")
		default:
			t.Fatalf("unexpected claimed participant %s", a.Participant)
		}
	}
}

func TestSwitchExecutorTwoRequestsAndTwoCardsActualProfileExecution(t *testing.T) {
	f := setupExecutorSwitchFixture(t)
	ctx := t.Context()
	reqA, cardsA := startRequestWithCards(t, f, "request A", "card-A1", "card-A2")
	reqB, cardsB := startRequestWithCards(t, f, "request B", "card-B1")
	cardA1, cardA2, cardB1 := cardsA[0], cardsA[1], cardsB[0]

	runCoordHandoffTurn(t, f, reqA.ID, cardA1.ID, cardA2.ID)
	runCoordHandoffTurn(t, f, reqB.ID, cardB1.ID)

	// Give cardA1 its own card-level override (dev-c) BEFORE its turn runs.
	switchExecutorForTest(t, f, reqA.ID, uuid.NewV4().String(), domain.SwitchExecutorInput{
		CardID: cardA1.ID, Profile: "dev-c", Version: f.devC.Version(),
	})

	runPreSwitchDevTurns(t, f, reqA, reqB, cardA1, cardA2, cardB1)
	blockEvID := latestACPBlockEventID(t, f.db, reqA.ID, cardA2.ID)

	// Switch role=developer on reqA to dev-b with exact expected_block_event_id:
	// MUST unblock cardA2, clear cardA2's old session, and MUST NOT touch cardA1's card override or session!
	swRes := switchExecutorForTest(t, f, reqA.ID, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Role: domain.ExecutorRoleDeveloper, Profile: "dev-b", Version: f.devB.Version(), ExpectedBlockEventID: blockEvID,
	})
	var sw domain.SwitchExecutorResult
	if err := json.Unmarshal(swRes.Body, &sw); err != nil {
		t.Fatal(err)
	}
	if len(sw.UnblockedParticipants) != 1 || sw.UnblockedParticipants[0] != cardA2.ID || len(sw.ResetParticipants) != 0 {
		t.Fatalf("unexpected switch result: %+v (cardA1 must be untouched!)", sw)
	}

	if _, err := f.ws.MutateRequest(ctx, store.RequestTarget{
		Action: "message", Actor: domain.RequestOwner, RequestID: reqB.ID,
	}, uuid.NewV4().String(), store.RequestInput{Recipient: cardB1.ID, Text: "continue B1"}); err != nil {
		t.Fatal(err)
	}
	verifyPostSwitchClaims(t, f, reqA, reqB, cardA1, cardA2, cardB1)

	// Verify cardA1 still retains its own session ("sess-cardA1-keep") and dev-c override when directed again!
	if _, err := f.ws.MutateRequest(ctx, store.RequestTarget{Action: "message", Actor: domain.RequestOwner, RequestID: reqA.ID}, uuid.NewV4().String(), store.RequestInput{
		Recipient: cardA1.ID, Text: "follow up on cardA1",
	}); err != nil {
		t.Fatal(err)
	}
	for {
		w1, snap1, proj1 := claimWithRuntime(t, f)
		if w1 == nil || w1.Assignment == nil {
			t.Fatalf("expected cardA1 re-claim, got nil")
		}
		if w1.Assignment.Participant == cardA1.ID {
			prof1, err := resolveClaimedProfileForDispatch(snap1, proj1, w1.Assignment)
			if err != nil || prof1.Model != "model-c" || w1.Assignment.Session != "sess-cardA1-keep" {
				t.Fatalf("cardA1 override/session clobbered by role switch: model=%s sess=%q err=%v", prof1.Model, w1.Assignment.Session, err)
			}
			break
		}
		recip := cardA1.ID
		if w1.Assignment.RequestID == reqB.ID {
			recip = domain.Coordinator
			if w1.Assignment.Participant == domain.Coordinator {
				recip = cardB1.ID
			}
		}
		completeTurnWithMessage(t, f, w1.Assignment, "sess-drain", recip, "drain")
	}
}

func TestSwitchExecutorABABlockEventIDReplayAndExternalGateGuards(t *testing.T) {
	f := setupExecutorSwitchFixture(t)
	ctx := t.Context()
	req, cards := startRequestWithCards(t, f, "ABA and gate test", "card-1")
	card := cards[0]

	runCoordHandoffTurn(t, f, req.ID, card.ID)
	dw1, _, _ := claimWithRuntime(t, f)
	startHead := runGitForPinTest(t, f.repoDir, "rev-parse", "HEAD")
	if err := f.db.StartACPPromptWithMeta(ctx, dw1.Assignment, "sd1", dw1.Assignment.ClaimedProfileKey, store.ACPTurnStart{TurnStartHead: &startHead}); err != nil {
		t.Fatal(err)
	}
	// Active turn fence: switching while running MUST return 409 Conflict!
	_, activeErr := f.db.SwitchRequestExecutor(ctx, store.RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		CardID: card.ID, Profile: "dev-b",
	}, func() (store.SwitchExecutorResolvedProfile, error) {
		return ResolveSwitchExecutorProfile(f.rt, "dev-b", "")
	})
	assertConflictError(t, activeErr, "switch while turn active")

	// Open candidate_commit_intent -> abort so card becomes ACP-blocked (event B1).
	if _, err := f.ws.MutateRequest(ctx, store.RequestTarget{Action: "move", Actor: card.ID, RequestID: req.ID, CardID: card.ID, Claim: dw1.Assignment.Claim}, uuid.NewV4().String(), store.RequestInput{State: "development", ExpectedVersion: card.Version}); err != nil {
		t.Fatal(err)
	}
	ciRes, err := f.db.SubmitCandidateCommitIntent(ctx, store.RequestTarget{Action: "submit-candidate", Actor: card.ID, RequestID: req.ID, CardID: card.ID, Claim: dw1.Assignment.Claim}, uuid.NewV4().String(), card.Version+1, "feat: pending")
	if err != nil {
		t.Fatal(err)
	}
	var intent domain.CandidateCommitIntent
	if err := json.Unmarshal(ciRes.Body, &intent); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.AbortCandidateCommitIntent(ctx, intent.ID, "failed commit", store.ACPTurnFinish{FailureKind: "rpc_error"}); err != nil {
		t.Fatal(err)
	}
	b1EventID := latestACPBlockEventID(t, f.db, req.ID, card.ID)

	// Switch with matching B1 under key K1 -> 200 OK, and replay survives offline catalog!
	k1 := uuid.NewV4().String()
	in1 := domain.SwitchExecutorInput{CardID: card.ID, Profile: "dev-b", ExpectedBlockEventID: b1EventID}
	res1 := switchExecutorForTest(t, f, req.ID, k1, in1)
	replay1, err := f.db.SwitchRequestExecutor(ctx, store.RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, k1, in1, func() (store.SwitchExecutorResolvedProfile, error) {
		return store.SwitchExecutorResolvedProfile{}, domain.Conflict("catalog offline during replay")
	})
	if err != nil || string(replay1.Body) != string(res1.Body) {
		t.Fatalf("replay mismatch: err=%v body=%s", err, replay1.Body)
	}

	// Claim attempt 2 and fail it with a NEW ACP block event B2 (ABA scenario!).
	dw2, _, _ := claimWithRuntime(t, f)
	if err := f.db.StartACPPrompt(ctx, dw2.Assignment, "sd2", dw2.Assignment.ClaimedProfileKey); err != nil {
		t.Fatal(err)
	}
	if err := f.db.FinishACPWithObservation(ctx, dw2.Assignment, "second failure", store.ACPTurnFinish{FailureKind: "rpc_error"}); err != nil {
		t.Fatal(err)
	}
	b2EventID := latestACPBlockEventID(t, f.db, req.ID, card.ID)
	if b2EventID == b1EventID {
		t.Fatalf("expected distinct B2 event ID")
	}

	// Stale expected_block_event_id = B1 with a NEW key MUST fail with 409 Conflict (ABA prevented)!
	_, abaErr := f.db.SwitchRequestExecutor(ctx, store.RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: req.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
		CardID: card.ID, Profile: "dev-c", ExpectedBlockEventID: b1EventID,
	}, func() (store.SwitchExecutorResolvedProfile, error) {
		return ResolveSwitchExecutorProfile(f.rt, "dev-c", "")
	})
	assertConflictError(t, abaErr, "ABA stale expected_block_event_id")

	// Fresh expected_block_event_id = B2 succeeds with AttemptNo=3!
	res2 := switchExecutorForTest(t, f, req.ID, uuid.NewV4().String(), domain.SwitchExecutorInput{
		CardID: card.ID, Profile: "dev-c", ExpectedBlockEventID: b2EventID,
	})
	var sw2 domain.SwitchExecutorResult
	if err := json.Unmarshal(res2.Body, &sw2); err != nil || sw2.Override.AttemptNo != 3 {
		t.Fatalf("unexpected sw2=%+v err=%v", sw2, err)
	}

	// Pre-dispatch fail-closed guard: mutating catalog profile version after claim rejects dispatch.
	dw3, snap3, proj3 := claimWithRuntime(t, f)
	if dw3 == nil || dw3.Assignment == nil {
		t.Fatal("expected dw3 claim")
	}
	tampered := *dw3.Assignment
	tampered.ClaimedProfileVersion = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	if _, err := resolveClaimedProfileForDispatch(snap3, proj3, &tampered); err == nil {
		t.Fatal("expected pre-dispatch version mismatch to fail closed")
	}
}

func assertSwitchAttemptNo(t *testing.T, raw []byte, want int64) {
	t.Helper()
	var sw domain.SwitchExecutorResult
	if err := json.Unmarshal(raw, &sw); err != nil || sw.Override.AttemptNo != want {
		t.Fatalf("got attempt=%d err=%v want %d", sw.Override.AttemptNo, err, want)
	}
}

func TestSwitchExecutorBoundProjectRealPreflightMonotonicAttemptsAndBlockGuard(t *testing.T) {
	f := setupExecutorSwitchFixture(t)
	ctx := t.Context()
	reqA, cardsA := startRequestWithCards(t, f, "bound preflight A", "card-A")
	reqB, cardsB := startRequestWithCards(t, f, "bound preflight B", "card-B")
	cardA, cardB := cardsA[0], cardsB[0]

	runCoordHandoffTurn(t, f, reqA.ID, cardA.ID)
	runCoordHandoffTurn(t, f, reqB.ID, cardB.ID)

	// Switch role twice (attempt 2 -> 3), then switch specific card (MUST be attempt 4, strictly monotonic!).
	assertSwitchAttemptNo(t, switchExecutorForTest(t, f, reqA.ID, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Role: domain.ExecutorRoleDeveloper, Profile: "dev-b", Version: f.devB.Version(),
	}).Body, 2)
	assertSwitchAttemptNo(t, switchExecutorForTest(t, f, reqA.ID, uuid.NewV4().String(), domain.SwitchExecutorInput{
		Role: domain.ExecutorRoleDeveloper, Profile: "dev-c", Version: f.devC.Version(),
	}).Body, 3)
	assertSwitchAttemptNo(t, switchExecutorForTest(t, f, reqA.ID, uuid.NewV4().String(), domain.SwitchExecutorInput{
		CardID: cardA.ID, Profile: "dev-b", Version: f.devB.Version(),
	}).Body, 4)

	// Verify REAL ACPWorkers.preflightTurn succeeds on bound project for BOTH:
	// - cardA (overridden to dev-b, AttemptNo=4)
	// - sibling cardB (project default dev-a, AttemptNo=1)
	instance, err := f.db.RequestInstance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	workers := &ACPWorkers{Database: f.db, Runtime: f.rt, Paths: local.Paths{DataDir: f.db.DataDir()}}
	var checkedA, checkedB bool
	for !checkedA || !checkedB {
		w, snap, proj := claimWithRuntime(t, f)
		if w == nil || w.Assignment == nil {
			t.Fatalf("expected claim (checkedA=%v checkedB=%v)", checkedA, checkedB)
		}
		a := w.Assignment
		prof, err := resolveClaimedProfileForDispatch(snap, proj, a)
		if err != nil {
			t.Fatalf("resolveClaimedProfileForDispatch(%s): %v", a.Participant, err)
		}
		_, _, _, _, reason, failObs, err := workers.preflightTurn(ctx, instance, snap, snap.Resolved.Config.Artelctl, a, prof, prof.Key(a.Workspace), w.RepoDir, f.ws)
		if err != nil || reason != "" {
			t.Fatalf("REAL preflightTurn failed for %s (model=%s): reason=%q failObs=%+v err=%v", a.Participant, prof.Model, reason, failObs, err)
		}
		switch a.Participant {
		case cardA.ID:
			checkedA = true
			if prof.Model != "model-b" || a.AttemptNo != 4 {
				t.Fatalf("cardA preflighted wrong profile/attempt: model=%s attempt=%d", prof.Model, a.AttemptNo)
			}
			// Fail cardA into ACP block and confirm switching WITHOUT expected_block_event_id is rejected 409!
			if err := f.db.StartACPPrompt(ctx, a, "s-a", a.ClaimedProfileKey); err != nil {
				t.Fatal(err)
			}
			if err := f.db.FinishACPWithObservation(ctx, a, "blocked after preflight", store.ACPTurnFinish{FailureKind: "rpc_error"}); err != nil {
				t.Fatal(err)
			}
			_, noIDErr := f.db.SwitchRequestExecutor(ctx, store.RequestTarget{Action: "switch-executor", Actor: domain.RequestOwner, RequestID: reqA.ID}, uuid.NewV4().String(), domain.SwitchExecutorInput{
				CardID: cardA.ID, Profile: "dev-c",
			}, func() (store.SwitchExecutorResolvedProfile, error) {
				return ResolveSwitchExecutorProfile(f.rt, "dev-c", "")
			})
			assertConflictError(t, noIDErr, "switch blocked card without expected_block_event_id")
		case cardB.ID:
			checkedB = true
			if prof.Model != "model-a" || a.AttemptNo != 1 {
				t.Fatalf("sibling cardB preflighted wrong profile/attempt: model=%s attempt=%d", prof.Model, a.AttemptNo)
			}
			// Verify a project binding version mismatch after claim STILL causes preflightTurn to fail closed!
			staleSnap := *snap
			staleSnap.Resolved.BoundProjects = map[string]domain.ProjectACPBinding{
				f.projID: {ProjectID: f.projID, Version: 99, CanonicalRoot: f.repoDir, RepoCommonDir: filepath.Join(f.repoDir, ".git")},
			}
			_, _, _, _, driftReason, driftObs, driftErr := workers.preflightTurn(ctx, instance, &staleSnap, snap.Resolved.Config.Artelctl, a, prof, prof.Key(a.Workspace), w.RepoDir, f.ws)
			if driftErr != nil || driftReason == "" || driftObs.FailureKind != acp.FailureConfig {
				t.Fatalf("expected FailureConfig after project binding version drift, got reason=%q obs=%+v err=%v", driftReason, driftObs, driftErr)
			}
			completeTurnWithMessage(t, f, a, "s-b", domain.Coordinator, "done B")
		}
	}
}
