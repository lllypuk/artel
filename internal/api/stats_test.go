package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type statsFixture struct {
	workAPI
	reqDone, reqBlocked, reqOwnerWait, reqLive, reqQueued string
	cardDone, cardRunning, cardDep                        string
	coordCred, devCred                                    app.RequestCredential
	observerCred                                          app.RequestCredential
	coordProfileKey                                       string
	fromTS, toTS                                          string
}

func setupStatsFixture(t *testing.T) statsFixture {
	t.Helper()
	f := workAPI{
		t:     t,
		path:  privateDBPath(t),
		owner: app.RequestCredential{Token: strings.Repeat("f", 64)},
	}
	f.reopen()
	t.Cleanup(func() { _ = f.store.Close() })
	f.project, _, _ = gitEventProject(t, f.store)

	obsToken := strings.Repeat("e", 64)
	if _, err := f.store.MutateObserver(t.Context(), store.ObserverOwnerMutation{
		ObserverID: uuid.NewV4().String(),
		Key:        uuid.NewV4().String(),
		Action:     "provision",
		Label:      "Fictional observer",
		Verifier:   local.TokenVerifier(obsToken),
	}); err != nil {
		t.Fatal(err)
	}

	sf := statsFixture{
		workAPI:         f,
		observerCred:    app.RequestCredential{Token: obsToken},
		coordProfileKey: "coord-prof-codex-01",
	}
	sf.seedCompletedRequest(t)
	sf.seedLiveRequests(t)
	return sf
}

func (sf *statsFixture) seedCompletedRequest(t *testing.T) {
	t.Helper()
	rDone := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Completed request with review return",
	}, 200))
	sf.reqDone = rDone.ID

	coord := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+sf.reqDone+"/credentials/coordinator", "", nil, 200))
	sf.coordCred = coord

	coordModel := "gpt-6.2-astra"
	codex := "codex"
	codexVer := "2.13.0"
	endTurn := "end_turn"
	claim1, err := sf.store.ClaimACPWithProfile(t.Context(), sf.project, func(string, string) store.ACPTurnProfile {
		return store.ACPTurnProfile{Key: sf.coordProfileKey, Model: &coordModel}
	})
	if err != nil || claim1 == nil {
		t.Fatalf("claim coordinator: %+v %v", claim1, err)
	}
	if err := sf.store.StartACPPromptWithMeta(t.Context(), claim1, "sess-coord-1", sf.coordProfileKey, store.ACPTurnStart{
		Adapter: &codex, AdapterVersion: &codexVer,
	}); err != nil {
		t.Fatal(err)
	}
	started := workDecode[domain.Request](t, sf.call(coord, "POST", "/acp/v1/requests/"+sf.reqDone+"/start", uuid.NewV4().String(), map[string]any{}, 200))
	if started.Workspace == nil || started.Workspace.Path == "" {
		t.Fatalf("expected started workspace on reqDone: %+v", started)
	}
	card := workDecode[domain.RequestCard](t, sf.call(coord, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards", uuid.NewV4().String(), map[string]string{
		"title": "Done card",
	}, 200))
	sf.cardDone = card.ID
	zero := int64(0)
	calls := int64(1)
	inTok := int64(100)
	outTok := int64(25)
	if err := sf.store.FinishACPWithObservation(t.Context(), claim1, "", store.ACPTurnFinish{
		Adapter: &codex, AdapterVersion: &codexVer, PromptFinished: true, StopReason: &endTurn,
		SessionCost: &store.ACPTurnCost{Amount: 0.25, Currency: "USD"},
		Usage: store.ACPTurnUsage{
			ModelCalls: &calls, InputTokens: &inTok, OutputTokens: &outTok, CachedReadTokens: &zero,
		},
	}); err != nil {
		t.Fatal(err)
	}

	dev := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+sf.reqDone+"/credentials/"+sf.cardDone, "", nil, 200))
	sf.devCred = dev

	devModel := "gemini-pro-orchestrator-neon"
	devProf := "dev-prof-agy-01"
	agy := "agy"
	agyVer := "1.5.28"
	claimDev, err := sf.store.ClaimACPWithProfile(t.Context(), sf.project, func(string, string) store.ACPTurnProfile {
		return store.ACPTurnProfile{Key: devProf, Model: &devModel}
	})
	if err != nil || claimDev == nil {
		t.Fatalf("claim developer: %+v %v", claimDev, err)
	}
	if err := sf.store.StartACPPromptWithMeta(t.Context(), claimDev, "sess-dev-1", devProf, store.ACPTurnStart{
		Adapter: &agy, AdapterVersion: &agyVer,
	}); err != nil {
		t.Fatal(err)
	}
	sha1 := commitWorktreeFile(t, started.Workspace.Path, "done.txt", "first\n", "first revision")
	sf.call(dev, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 1,
	}, 200)
	sf.call(dev, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 2, "revision": sha1,
	}, 200)
	// Request rework and resubmit before accepting so review_returns == 1.
	sf.call(coord, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": domain.CardReviewActionRework, "expected_version": 3, "reason": "add missing newline",
	}, 200)
	sha2 := commitWorktreeFile(t, started.Workspace.Path, "done.txt", "second\n", "second revision")
	sf.call(dev, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": domain.CardReviewActionResubmit, "expected_version": 4, "revision": sha2,
	}, 200)
	devIn := int64(80)
	devOut := int64(20)
	if err := sf.store.FinishACPWithObservation(t.Context(), claimDev, "", store.ACPTurnFinish{
		Adapter: &agy, AdapterVersion: &agyVer, PromptFinished: true, StopReason: &endTurn,
		Usage: store.ACPTurnUsage{InputTokens: &devIn, OutputTokens: &devOut},
	}); err != nil {
		t.Fatal(err)
	}

	sf.call(coord, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 5, "reason": "verified",
	}, 200)
	sf.call(coord, "POST", "/acp/v1/requests/"+sf.reqDone+"/close", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "verified local commit", "summary": "completed stats fixture request",
	}, 200)

	// Capture an exclusive boundary right after reqDone finishes so live requests created next are outside [fromTS, toTS).
	sf.fromTS = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	time.Sleep(5 * time.Millisecond)
	sf.toTS = time.Now().UTC().Format(time.RFC3339Nano)
	time.Sleep(5 * time.Millisecond)
}

func (sf *statsFixture) seedLiveRequests(t *testing.T) {
	t.Helper()
	sf.seedBlockedAndWaitingRequests(t)
	sf.seedRunningAndQueuedRequests(t)
}

func (sf *statsFixture) seedBlockedAndWaitingRequests(t *testing.T) {
	t.Helper()
	// 1) Blocked requests: one setup failure (failed_start) and one timeout, both with unknown profile_key.
	rFail := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Setup failure request",
	}, 200))
	cFail, err := sf.store.ClaimACP(t.Context(), sf.project)
	if err != nil || cFail == nil || cFail.RequestID != rFail.ID {
		t.Fatalf("claim failed-start request: %+v %v", cFail, err)
	}
	if err := sf.store.FinishACPWithObservation(t.Context(), cFail, "setup error", store.ACPTurnFinish{
		FailureKind: "config",
	}); err != nil {
		t.Fatal(err)
	}

	rBlk := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Blocked request",
	}, 200))
	sf.reqBlocked = rBlk.ID
	cBlk, err := sf.store.ClaimACP(t.Context(), sf.project)
	if err != nil || cBlk == nil || cBlk.RequestID != sf.reqBlocked {
		t.Fatalf("claim blocked request: %+v %v", cBlk, err)
	}
	if err := sf.store.FinishACPWithObservation(t.Context(), cBlk, "blocked by timeout", store.ACPTurnFinish{
		FailureKind: "timeout",
	}); err != nil {
		t.Fatal(err)
	}

	// 2) Waiting for owner decision: claim coordinator BEFORE posting the unanswered decision.
	rWait := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Owner decision wait",
	}, 200))
	sf.reqOwnerWait = rWait.ID
	coordWait := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+sf.reqOwnerWait+"/credentials/coordinator", "", nil, 200))
	cWait, err := sf.store.ClaimACP(t.Context(), sf.project)
	if err != nil || cWait == nil || cWait.RequestID != sf.reqOwnerWait {
		t.Fatalf("claim owner-wait request: %+v %v", cWait, err)
	}
	if err := sf.store.StartACPPrompt(t.Context(), cWait, "sess-wait-coord", "coord-prof"); err != nil {
		t.Fatal(err)
	}
	sf.call(coordWait, "POST", "/acp/v1/requests/"+sf.reqOwnerWait+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	sf.call(coordWait, "POST", "/acp/v1/requests/"+sf.reqOwnerWait+"/decisions", uuid.NewV4().String(), map[string]any{
		"question":       "SECRET_QUESTION_MUST_NOT_LEAK",
		"scope":          "scope",
		"options":        []string{"a", "b"},
		"recommendation": "a",
	}, 200)
	if err := sf.store.FinishACPWithObservation(t.Context(), cWait, "", store.ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}
}

func (sf *statsFixture) seedRunningAndQueuedRequests(t *testing.T) {
	t.Helper()
	// 3) Running developer card + dependency waiting card: claim coordinator before adding cards, then claim running card before creating rQueued.
	rLive := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Live running and dependency wait",
	}, 200))
	sf.reqLive = rLive.ID
	coordLive := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+sf.reqLive+"/credentials/coordinator", "", nil, 200))
	cCoordLive, err := sf.store.ClaimACP(t.Context(), sf.project)
	if err != nil || cCoordLive == nil || cCoordLive.RequestID != sf.reqLive {
		t.Fatalf("claim live coordinator: %+v %v", cCoordLive, err)
	}
	if err := sf.store.StartACPPrompt(t.Context(), cCoordLive, "sess-live-coord", "coord-prof"); err != nil {
		t.Fatal(err)
	}
	sf.call(coordLive, "POST", "/acp/v1/requests/"+sf.reqLive+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	cRun := workDecode[domain.RequestCard](t, sf.call(coordLive, "POST", "/acp/v1/requests/"+sf.reqLive+"/cards", uuid.NewV4().String(), map[string]string{
		"title": "Running card",
	}, 200))
	cDep := workDecode[domain.RequestCard](t, sf.call(coordLive, "POST", "/acp/v1/requests/"+sf.reqLive+"/cards", uuid.NewV4().String(), map[string]any{
		"title":      "Dependent card",
		"depends_on": []string{cRun.ID},
	}, 200))
	sf.cardRunning = cRun.ID
	sf.cardDep = cDep.ID
	if err := sf.store.FinishACPWithObservation(t.Context(), cCoordLive, "", store.ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	// Claim cardRunning and start prompt so it stays open in running state.
	openDev, err := sf.store.ClaimACPWithProfile(t.Context(), sf.project, func(string, string) store.ACPTurnProfile {
		m := "gemini-pro-orchestrator-neon"
		return store.ACPTurnProfile{Key: "dev-prof-agy-01", Model: &m}
	})
	if err != nil || openDev == nil || openDev.Participant != sf.cardRunning {
		t.Fatalf("claim running card: %+v %v", openDev, err)
	}
	agy := "agy"
	if err := sf.store.StartACPPromptWithMeta(t.Context(), openDev, "sess-live-1", "dev-prof-agy-01", store.ACPTurnStart{
		Adapter: &agy,
	}); err != nil {
		t.Fatal(err)
	}

	// 4) Queued request created while cardRunning holds the project slot.
	rQueued := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Queued request",
	}, 200))
	sf.reqQueued = rQueued.ID
}

func assertProjectAndRequestStats(t *testing.T, sf statsFixture) {
	t.Helper()
	projRaw := sf.call(sf.owner, "GET", "/v1/stats/projects/"+sf.project, "", nil, 200)
	if strings.Contains(string(projRaw), "SECRET_QUESTION_MUST_NOT_LEAK") {
		t.Fatal("stats leaked decision text")
	}
	proj := workDecode[store.ProjectMetricsReport](t, projRaw)
	if proj.Live.Counts.RunningAssignments != 1 || proj.Live.Counts.QueuedAssignments != 1 ||
		proj.Live.Counts.BlockedAssignments != 2 || proj.Live.Counts.WaitingForOwnerDecisions != 1 ||
		proj.Live.Counts.DependencyWaitingCards != 1 {
		t.Fatalf("unexpected live counts: %+v", proj.Live.Counts)
	}
	if proj.Quality.ReviewReturns != 1 || proj.Autonomy.CompletedWithoutRecordedOwnerHelp != 1 {
		t.Fatalf("unexpected quality/autonomy: quality=%+v autonomy=%+v", proj.Quality, proj.Autonomy)
	}

	histRaw := sf.call(sf.owner, "GET", "/v1/stats/projects/"+sf.project+"?from="+sf.fromTS+"&to="+sf.toTS, "", nil, 200)
	hist := workDecode[store.ProjectMetricsReport](t, histRaw)
	if hist.Flow.RequestsIncoming != 1 || hist.Flow.RequestsCompleted != 1 || hist.Flow.RequestsBacklog.Total != 0 {
		t.Fatalf("unexpected historical flow: %+v", hist.Flow)
	}
	if hist.Live.Counts.RunningAssignments != 1 {
		t.Fatalf("live snapshot should reflect server as_of: %+v", hist.Live.Counts)
	}

	plus5 := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05.123") + "%2B05:00"
	sf.call(sf.owner, "GET", "/v1/stats/projects/"+sf.project+"?from="+plus5, "", nil, 200)

	reqDone := workDecode[store.RequestMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/requests/"+sf.reqDone, "", nil, 200))
	if reqDone.Flow.State != "done" || len(reqDone.Cards) != 1 || reqDone.Usage.CachedReadTokens.Total == nil || *reqDone.Usage.CachedReadTokens.Total != 0 {
		t.Fatalf("unexpected completed request metrics: %+v", reqDone)
	}
	reqLiveHist := workDecode[store.RequestMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/requests/"+sf.reqLive+"?from="+sf.fromTS+"&to="+sf.toTS, "", nil, 200))
	if reqLiveHist.Flow.State != "not_created" {
		t.Fatalf("expected not_created in historical window before request creation, got %+v", reqLiveHist.Flow)
	}
}

func assertCardAndAgentStats(t *testing.T, sf statsFixture) {
	t.Helper()
	cardRep := workDecode[store.CardMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/tasks/"+sf.cardDone+"?request_id="+sf.reqDone, "", nil, 200))
	if cardRep.CardID != sf.cardDone || cardRep.Quality.LifetimeReviewSubmissions != 2 || cardRep.Quality.FirstPassAccepted == nil || *cardRep.Quality.FirstPassAccepted {
		t.Fatalf("unexpected card metrics: %+v", cardRep)
	}
	if cardRep.DeveloperEffort.ClaimedTurns != 1 {
		t.Fatalf("expected coordinator effort excluded from card developer_effort: %+v", cardRep.DeveloperEffort)
	}

	byProfile := workDecode[store.AgentMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/agents?project_id="+sf.project+"&profile_key="+sf.coordProfileKey, "", nil, 200))
	if len(byProfile.Groups) != 1 || byProfile.Totals.Usage.ACPTurns != 1 ||
		byProfile.Totals.Usage.Cost.ReportedTurns != 1 || len(byProfile.Totals.Usage.Cost.ByCurrency) != 1 {
		t.Fatalf("unexpected profile_key filtered agent report: %+v", byProfile)
	}
	unknownProf := workDecode[store.AgentMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/agents?project_id="+sf.project+"&profile_key=unknown", "", nil, 200))
	if len(unknownProf.Groups) != 1 || unknownProf.Totals.Reliability.FailedStarts != 1 || unknownProf.Totals.Reliability.Timeouts != 1 {
		t.Fatalf("unexpected unknown profile_key agent report: %+v", unknownProf)
	}
}

func assertClaudeAdapterAgentStats(t *testing.T, sf statsFixture) {
	t.Helper()
	claudeProj := eventProject(t, sf.store)
	req := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": claudeProj,
		"goal":       "Claude adapter stats filter check",
	}, 200))
	claudeModel := "claude-sonnet-4-5"
	claudeProf := "coord-prof-claude-01"
	claude := "claude"
	claudeVer := "0.21.0"
	endTurn := "end_turn"
	claim, err := sf.store.ClaimACPWithProfile(t.Context(), claudeProj, func(string, string) store.ACPTurnProfile {
		return store.ACPTurnProfile{Key: claudeProf, Model: &claudeModel}
	})
	if err != nil || claim == nil || claim.RequestID != req.ID {
		t.Fatalf("claim claude coordinator: %+v %v", claim, err)
	}
	if err := sf.store.StartACPPromptWithMeta(t.Context(), claim, "sess-claude-1", claudeProf, store.ACPTurnStart{
		Adapter: &claude, AdapterVersion: &claudeVer,
	}); err != nil {
		t.Fatal(err)
	}
	inTok := int64(120)
	outTok := int64(45)
	cacheRead := int64(300)
	cacheWrite := int64(50)
	if err := sf.store.FinishACPWithObservation(t.Context(), claim, "", store.ACPTurnFinish{
		Adapter: &claude, AdapterVersion: &claudeVer, PromptFinished: true, StopReason: &endTurn,
		SessionCost: &store.ACPTurnCost{Amount: 0.08, Currency: "USD"},
		Usage: store.ACPTurnUsage{
			InputTokens: &inTok, OutputTokens: &outTok, CachedReadTokens: &cacheRead, CachedWriteTokens: &cacheWrite,
		},
	}); err != nil {
		t.Fatal(err)
	}

	byClaude := workDecode[store.AgentMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/agents?project_id="+claudeProj+"&request_id="+req.ID+"&adapter=claude", "", nil, 200))
	if len(byClaude.Groups) != 1 || byClaude.Groups[0].Key.Adapter == nil || *byClaude.Groups[0].Key.Adapter != "claude" ||
		byClaude.Totals.Usage.ACPTurns != 1 ||
		byClaude.Totals.Usage.InputTokens.Total == nil || *byClaude.Totals.Usage.InputTokens.Total != 120 ||
		byClaude.Totals.Usage.CachedWriteTokens.Total == nil || *byClaude.Totals.Usage.CachedWriteTokens.Total != 50 ||
		byClaude.Totals.Usage.ModelCalls.Total != nil || byClaude.Totals.Usage.TotalTokens.Total != nil ||
		byClaude.Totals.Usage.Cost.ReportedTurns != 1 {
		t.Fatalf("unexpected claude adapter agent report: %+v", byClaude)
	}
}

func TestStatsEndpointsContractAndProjections(t *testing.T) {
	sf := setupStatsFixture(t)
	assertProjectAndRequestStats(t, sf)
	assertCardAndAgentStats(t, sf)
	assertClaudeAdapterAgentStats(t, sf)
}

func TestStatsEndpointsValidationAndAuthBoundaries(t *testing.T) {
	sf := setupStatsFixture(t)

	// Invalid queries, client as_of, malformed timestamps, inverted periods, and bad IDs.
	for _, path := range []string{
		"/v1/stats/projects/" + sf.project + "?as_of=" + sf.toTS,
		"/v1/stats/requests/" + sf.reqDone + "?as_of=" + sf.toTS,
		"/v1/stats/requests/" + sf.reqDone + "/reviews?as_of=" + sf.toTS,
		"/v1/stats/requests/" + sf.reqDone + "/reviews?from=" + sf.fromTS,
		"/v1/stats/requests/" + sf.reqDone + "/reviews?unknown=1",
		"/v1/stats/requests/" + sf.reqDone + "/reviews?a=1;b=2",
		"/v1/stats/tasks/" + sf.cardDone + "?as_of=" + sf.toTS,
		"/v1/stats/agents?as_of=" + sf.toTS,
		"/v1/stats/projects/not-a-uuid",
		"/v1/stats/requests/00000000-0000-0000-0000-000000000000",
		"/v1/stats/requests/not-a-uuid/reviews",
		"/v1/stats/requests/00000000-0000-0000-0000-000000000000/reviews",
		"/v1/stats/tasks/" + sf.cardDone + "?request_id=bad",
		"/v1/stats/projects/" + sf.project + "?from=not-rfc3339",
		"/v1/stats/projects/" + sf.project + "?from=" + sf.toTS + "&to=" + sf.fromTS,
		"/v1/stats/projects/" + sf.project + "?from=" + sf.fromTS + "&from=" + sf.toTS,
		"/v1/stats/projects/" + sf.project + "?from=",
		"/v1/stats/projects/" + sf.project + "?unknown=1",
		"/v1/stats/projects/" + sf.project + "?from=" + sf.fromTS + ";to=" + sf.toTS,
		"/v1/stats/agents?role=owner",
		"/v1/stats/agents?adapter=unsupported",
		"/v1/stats/agents?profile_key=",
		"/v1/stats/agents?profile_key=bad%00key",
		"/v1/stats/agents?model=bad%0Amodel",
	} {
		sf.call(sf.owner, "GET", path, "", nil, 400)
	}

	// Missing / mismatched resources return 404.
	missingID := uuid.NewV4().String()
	otherProj := eventProject(t, sf.store)
	sf.call(sf.owner, "GET", "/v1/stats/projects/"+missingID, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/requests/"+missingID, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/requests/"+missingID+"/reviews", "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/tasks/"+missingID, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/tasks/"+sf.cardDone+"?request_id="+sf.reqLive, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/agents?project_id="+missingID, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/agents?request_id="+missingID, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/agents?card_id="+missingID, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/agents?project_id="+otherProj+"&request_id="+sf.reqDone, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/agents?request_id="+sf.reqLive+"&card_id="+sf.cardDone, "", nil, 404)
	sf.call(sf.owner, "GET", "/v1/stats/agents?project_id="+otherProj+"&card_id="+sf.cardDone, "", nil, 404)

	// Scoped ACP credentials (with and without X-Artel-Participant), observer credential, and bad tokens get 401.
	coordNoHdr := app.RequestCredential{Token: sf.coordCred.Token}
	devNoHdr := app.RequestCredential{Token: sf.devCred.Token}
	wrong := app.RequestCredential{Token: strings.Repeat("1", 64)}
	empty := app.RequestCredential{}
	statsPaths := []string{
		"/v1/stats/projects/" + sf.project,
		"/v1/stats/requests/" + sf.reqDone,
		"/v1/stats/requests/" + sf.reqDone + "/reviews",
		"/v1/stats/tasks/" + sf.cardDone,
		"/v1/stats/agents",
	}
	for _, cred := range []app.RequestCredential{empty, wrong, sf.coordCred, coordNoHdr, sf.devCred, devNoHdr, sf.observerCred} {
		for _, p := range statsPaths {
			sf.call(cred, "GET", p, "", nil, 401)
		}
	}

	// Scoped ACP credentials retain their normal /acp/v1/requests access.
	sf.call(sf.coordCred, "GET", "/acp/v1/requests/"+sf.reqDone, "", nil, 200)
	sf.call(sf.devCred, "GET", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone, "", nil, 200)

	// Operational lookup errors in verifyAgentQueryRefs propagate as 500 instead of 404.
	rawDB, err := sql.Open("sqlite", sf.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	if _, err := rawDB.ExecContext(t.Context(), `PRAGMA busy_timeout=5000; PRAGMA foreign_keys=OFF; DROP TABLE request_cards;`); err != nil {
		t.Fatal(err)
	}
	sf.call(sf.owner, "GET", "/v1/stats/agents?card_id="+sf.cardDone, "", nil, 500)
	if _, err := rawDB.ExecContext(t.Context(), `DROP TABLE work_requests;`); err != nil {
		t.Fatal(err)
	}
	sf.call(sf.owner, "GET", "/v1/stats/agents?request_id="+sf.reqDone, "", nil, 500)
}

func seedStatsHandoffFactMarker(t *testing.T, sf statsFixture) (claimID, receiptKey, messageID, messageText string) {
	t.Helper()
	rawDB, err := sql.Open("sqlite", sf.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawDB.Close() }()
	if _, err := rawDB.ExecContext(t.Context(), `PRAGMA busy_timeout=5000`); err != nil {
		t.Fatal(err)
	}
	var requestID, participant, claimedAt string
	if err := rawDB.QueryRowContext(t.Context(), `SELECT claim_id,request_id,participant,claimed_at
 FROM acp_turns WHERE request_id=? AND role='developer' AND status='closed' ORDER BY rowid LIMIT 1`, sf.reqDone).
		Scan(&claimID, &requestID, &participant, &claimedAt); err != nil {
		t.Fatal(err)
	}
	messageID = uuid.NewV4().String()
	receiptKey = uuid.NewV4().String()
	messageText = "Server-side handoff recovery: PRIVATE_FACT_MESSAGE_TEXT"
	messageRaw, err := json.Marshal(domain.ChannelMessage{
		ID: messageID, RequestID: requestID, Author: participant, Recipient: domain.Coordinator,
		Text: messageText, CreatedAt: claimedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), `INSERT INTO request_channel(record,id,request_id) VALUES(?,?,?)`,
		string(messageRaw), messageID, requestID); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), `INSERT INTO mutation_receipts(key,method,path,payload_hash,status,body) VALUES(?,'ACP','handoff_fact','fixture',200,'{}')`,
		receiptKey); err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(t.Context(), `INSERT INTO acp_handoff_fact_messages(
 claim_id,request_id,participant,message_id,receipt_key,start_head,head_revision,created_at
) VALUES(?,?,?,?,?,?,?,?)`,
		claimID, requestID, participant, messageID, receiptKey, strings.Repeat("a", 40), strings.Repeat("b", 40), claimedAt); err != nil {
		t.Fatal(err)
	}
	return claimID, receiptKey, messageID, messageText
}

func assertStatsHandoffReliability(t *testing.T, label string, rel store.ReliabilityMetrics, wantFacts int) {
	t.Helper()
	if rel.HandoffFactMessages != wantFacts || rel.CompletedTurns == 0 || rel.OwnerUnblocksPer100CompletedTurns == nil {
		t.Fatalf("%s: unexpected reliability handoff fields: %+v", label, rel)
	}
	wantRate := float64(rel.ConfirmedOwnerUnblocks) * 100 / float64(rel.CompletedTurns)
	if diff := *rel.OwnerUnblocksPer100CompletedTurns - wantRate; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("%s: owner unblocks rate=%v want=%v (%+v)", label, *rel.OwnerUnblocksPer100CompletedTurns, wantRate, rel)
	}
}

func assertStatsHandoffNoPrivateLeak(t *testing.T, label string, raw []byte, private ...string) {
	t.Helper()
	for _, value := range private {
		if strings.Contains(string(raw), value) {
			t.Fatalf("%s leaked private handoff data %q: %s", label, value, raw)
		}
	}
}

func TestStatsHandoffRecoveryReliabilityFieldsAndPrivacy(t *testing.T) {
	sf := setupStatsFixture(t)
	claimID, receiptKey, messageID, messageText := seedStatsHandoffFactMarker(t, sf)

	projectRaw := sf.call(sf.owner, "GET", "/v1/stats/projects/"+sf.project, "", nil, 200)
	assertStatsHandoffNoPrivateLeak(t, "project stats", projectRaw, claimID, receiptKey, messageID, messageText, "sess-dev-1", "sess-coord-1")
	projectRep := workDecode[store.ProjectMetricsReport](t, projectRaw)
	assertStatsHandoffReliability(t, "project", projectRep.Reliability, 1)

	requestRaw := sf.call(sf.owner, "GET", "/v1/stats/requests/"+sf.reqDone, "", nil, 200)
	assertStatsHandoffNoPrivateLeak(t, "request stats", requestRaw, claimID, receiptKey, messageID, messageText)
	requestRep := workDecode[store.RequestMetricsReport](t, requestRaw)
	assertStatsHandoffReliability(t, "request", requestRep.Reliability, 1)

	cardRep := workDecode[store.CardMetricsReport](t, sf.call(sf.owner, "GET", "/v1/stats/tasks/"+sf.cardDone+"?request_id="+sf.reqDone, "", nil, 200))
	assertStatsHandoffReliability(t, "card", cardRep.Reliability, 1)
}

func runHTTPStatsBehindClaim(t *testing.T, sf *workAPI, path string) (time.Time, *store.ACPAssignment, []byte) {
	t.Helper()
	inTx := make(chan struct{})
	release := make(chan struct{})
	type claimRes struct {
		claim *store.ACPAssignment
		err   error
	}
	claimDone := make(chan claimRes, 1)
	go func() {
		c, err := sf.store.ClaimACPWithProfile(t.Context(), sf.project, func(string, string) store.ACPTurnProfile {
			close(inTx)
			<-release
			m := "gpt-6.2-astra"
			return store.ACPTurnProfile{Key: "coord-prof", Model: &m}
		})
		claimDone <- claimRes{claim: c, err: err}
	}()
	<-inTx

	httpStarted := make(chan struct{})
	httpDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequestWithContext(t.Context(), "GET", path, nil)
		req.Host = "127.0.0.1:7331"
		req.Header.Set("Authorization", "Bearer "+sf.owner.Token)
		rec := httptest.NewRecorder()
		close(httpStarted)
		sf.handler.ServeHTTP(rec, req)
		httpDone <- rec
	}()
	<-httpStarted
	time.Sleep(25 * time.Millisecond)
	select {
	case rec := <-httpDone:
		t.Fatalf("HTTP stats %s returned before writer committed: status=%d body=%s", path, rec.Code, rec.Body.String())
	default:
	}
	beforeRelease := time.Now().UTC()
	close(release)

	cr := <-claimDone
	if cr.err != nil || cr.claim == nil {
		t.Fatalf("claim failed: %+v %v", cr.claim, cr.err)
	}
	rec := <-httpDone
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	return beforeRelease, cr.claim, rec.Body.Bytes()
}

func assertAsOfNotBeforeWriter(t *testing.T, label, rawAsOf string, beforeRelease time.Time, claim *store.ACPAssignment, running []store.LiveRunningItem) {
	t.Helper()
	asOf, err := time.Parse(time.RFC3339Nano, rawAsOf)
	if err != nil {
		t.Fatal(err)
	}
	if asOf.Before(beforeRelease) || asOf.Before(claim.ClaimedAt) {
		t.Fatalf("%s window.as_of %s precedes writer commit (%s) or claim (%s)", label, asOf, beforeRelease, claim.ClaimedAt)
	}
	if len(running) != 1 || running[0].ClaimID != claim.Claim {
		t.Fatalf("%s unexpected live running items: %+v", label, running)
	}
	if running[0].ElapsedMS == nil || *running[0].ElapsedMS < 0 {
		t.Fatalf("%s negative elapsed_ms: %+v", label, running[0])
	}
}

func TestStatsHTTPDefaultAsOfWaitsBehindWriter(t *testing.T) {
	sf := workAPI{
		t:     t,
		path:  privateDBPath(t),
		owner: app.RequestCredential{Token: strings.Repeat("f", 64)},
	}
	sf.reopen()
	t.Cleanup(func() { _ = sf.store.Close() })
	sf.project, _, _ = gitEventProject(t, sf.store)
	reqObj := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": sf.project,
		"goal":       "Wait for snapshot as_of",
	}, 200))

	beforeRelease, coordClaim, projBody := runHTTPStatsBehindClaim(t, &sf, "/v1/stats/projects/"+sf.project)
	projRep := workDecode[store.ProjectMetricsReport](t, projBody)
	assertAsOfNotBeforeWriter(t, "project", projRep.Window.AsOf, beforeRelease, coordClaim, projRep.Live.Running)
	if projRep.Effort.Coordinator.ClaimedTurns != 1 {
		t.Fatalf("expected coordinator claim in effort: %+v", projRep.Effort.Coordinator)
	}

	coord := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+reqObj.ID+"/credentials/coordinator", "", nil, 200))
	codex := "codex"
	if err := sf.store.StartACPPromptWithMeta(t.Context(), coordClaim, "sess-coord", "coord-prof", store.ACPTurnStart{Adapter: &codex}); err != nil {
		t.Fatal(err)
	}
	sf.call(coord, "POST", "/acp/v1/requests/"+reqObj.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200)
	card := workDecode[domain.RequestCard](t, sf.call(coord, "POST", "/acp/v1/requests/"+reqObj.ID+"/cards", uuid.NewV4().String(), map[string]string{"title": "concurrent card"}, 200))
	if err := sf.store.FinishACPWithObservation(t.Context(), coordClaim, "", store.ACPTurnFinish{PromptFinished: true}); err != nil {
		t.Fatal(err)
	}

	beforeDevRelease, devClaim, reqBody := runHTTPStatsBehindClaim(t, &sf, "/v1/stats/requests/"+reqObj.ID)
	if devClaim.Participant != card.ID {
		t.Fatalf("expected developer claim for %s, got %+v", card.ID, devClaim)
	}
	reqRep := workDecode[store.RequestMetricsReport](t, reqBody)
	assertAsOfNotBeforeWriter(t, "request", reqRep.Window.AsOf, beforeDevRelease, devClaim, reqRep.Live.Running)
	if len(reqRep.Cards) != 1 || reqRep.Cards[0].CardID != card.ID || reqRep.Cards[0].DeveloperEffort.ClaimedTurns != 1 {
		t.Fatalf("unexpected request card effort after concurrent claim: %+v", reqRep.Cards)
	}
}

func runRecordedACPTurn(t *testing.T, s *store.Store, proj, sess, prof, adapter string, inTok, outTok int64, body func()) {
	t.Helper()
	claim, err := s.ClaimACP(t.Context(), proj)
	if err != nil || claim == nil {
		t.Fatalf("claim %s: %+v %v", sess, claim, err)
	}
	if err := s.StartACPPromptWithMeta(t.Context(), claim, sess, prof, store.ACPTurnStart{Adapter: &adapter}); err != nil {
		t.Fatal(err)
	}
	body()
	endTurn := "end_turn"
	if err := s.FinishACPWithObservation(t.Context(), claim, "", store.ACPTurnFinish{
		Adapter: &adapter, PromptFinished: true, StopReason: &endTurn,
		Usage: store.ACPTurnUsage{InputTokens: &inTok, OutputTokens: &outTok},
	}); err != nil {
		t.Fatal(err)
	}
}

func runRecordedReviewRound(t *testing.T, s *store.Store, proj string, finish store.ReviewFinish) {
	t.Helper()
	time.Sleep(2 * time.Millisecond)
	claimed, err := s.ClaimReview(t.Context(), proj, 3)
	if err != nil || claimed == nil {
		t.Fatalf("claim review: %+v %v", claimed, err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := s.FinishReview(t.Context(), claimed, finish, 3); err != nil {
		t.Fatal(err)
	}
}

func assertReviewStatsHTTPResult(t *testing.T, raw []byte, worktreePath string) {
	t.Helper()
	bodyText := string(raw)
	for _, secret := range []string{
		"PRIVATE_GOAL_MUST_NOT_LEAK", "PRIVATE_CARD_TITLE_MUST_NOT_LEAK",
		"PRIVATE_VERIFICATION_MUST_NOT_LEAK", "PRIVATE_FINDING_TITLE",
		"PRIVATE_FINDING_BODY", "PRIVATE_FIX", "PRIVATE_CLOSE_SUMMARY",
		worktreePath,
	} {
		if strings.Contains(bodyText, secret) {
			t.Fatalf("review stats leaked private content %q: %s", secret, bodyText)
		}
	}
	rep := workDecode[store.RequestReviewsMetricsReport](t, raw)
	if rep.RequestState != "done" || !rep.ReviewRequired || len(rep.Rounds) != 2 || len(rep.ACP.Intervals) != 5 {
		t.Fatalf("unexpected report shape: %+v", rep)
	}
	if rep.Revmux.DurationMS.Total == nil || *rep.Revmux.DurationMS.Total != 6400 ||
		rep.Revmux.Tokens.Total == nil || *rep.Revmux.Tokens.Total != 18500 {
		t.Fatalf("unexpected revmux totals: %+v", rep.Revmux)
	}
	if rep.ACP.Totals.Usage.ACPTurns != 4 || rep.ACP.Totals.Usage.InputTokens.Total == nil || *rep.ACP.Totals.Usage.InputTokens.Total != 650 {
		t.Fatalf("unexpected ACP totals: %+v", rep.ACP.Totals)
	}
	if rep.ACP.Intervals[0].Usage.ACPTurns != 2 || rep.ACP.Intervals[2].Usage.ACPTurns != 1 || rep.ACP.Intervals[4].Usage.ACPTurns != 1 ||
		rep.ACP.Intervals[4].Effort.Developer.ClaimedTurns != 0 {
		t.Fatalf("unexpected ACP interval attribution: %+v", rep.ACP.Intervals)
	}
}

func TestRequestReviewsStatsEndpointMajorReworkPassAndPrivacy(t *testing.T) {
	sf := workAPI{
		t:     t,
		path:  privateDBPath(t),
		owner: app.RequestCredential{Token: strings.Repeat("f", 64)},
	}
	s, err := store.Open(t.Context(), sf.path)
	if err != nil {
		t.Fatal(err)
	}
	sf.store = s
	t.Cleanup(func() { _ = sf.store.Close() })
	ws := app.NewRequestWorkspaces(sf.store, filepath.Dir(sf.path))
	sf.handler = protectWorkFixture(t, sf.store, sf.owner.Token, "127.0.0.1:7331", New(t.Context(), sf.store, WithRequestWorkspaces(ws)))
	proj, _, _ := gitEventProject(t, sf.store)
	sf.project = proj
	ws.SetReviewPolicies(map[string]store.ReviewPolicy{proj: {MaxRounds: 3}})
	sf.call(sf.owner, "PATCH", "/v1/projects/"+proj, uuid.NewV4().String(), map[string]any{
		"expected_version": 1, "review_mode": "revmux",
	}, 200)

	req := workDecode[domain.Request](t, sf.call(sf.owner, "POST", "/acp/v1/requests", uuid.NewV4().String(), map[string]string{
		"project_id": proj,
		"goal":       "PRIVATE_GOAL_MUST_NOT_LEAK",
	}, 200))
	coord := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/coordinator", "", nil, 200))

	var started domain.Request
	var card domain.RequestCard
	runRecordedACPTurn(t, sf.store, proj, "sess-c1", "coord-prof", "codex", 100, 25, func() {
		started = workDecode[domain.Request](t, sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/start", uuid.NewV4().String(), map[string]any{}, 200))
		card = workDecode[domain.RequestCard](t, sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards", uuid.NewV4().String(), map[string]string{
			"title": "PRIVATE_CARD_TITLE_MUST_NOT_LEAK",
		}, 200))
	})

	dev := workDecode[app.RequestCredential](t, sf.call(sf.owner, "GET", "/acp/v1/requests/"+req.ID+"/credentials/"+card.ID, "", nil, 200))
	var sha1 string
	runRecordedACPTurn(t, sf.store, proj, "sess-d1", "dev-prof", "agy", 200, 40, func() {
		sha1 = commitWorktreeFile(t, started.Workspace.Path, "f.txt", "v1\n", "v1")
		sf.call(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "development", "expected_version": 1,
		}, 200)
		sf.call(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "expected_version": 2, "revision": sha1,
		}, 200)
	})

	sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 3, "reason": "verified v1",
	}, 200)
	sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha1, "verification": "PRIVATE_VERIFICATION_MUST_NOT_LEAK",
		"card_versions": []string{card.ID + "@4"},
	}, 200)

	ec1, dur1, tok1 := 1, int64(4100), int64(12000)
	runRecordedReviewRound(t, sf.store, proj, store.ReviewFinish{
		State: domain.RequestReviewFailed, ExitCode: &ec1, GatePassed: false, GatingCount: 1,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Findings: []domain.RequestReviewFinding{{
			ID: "m1", File: "f.txt", Line: 1, Severity: "major", Confidence: 95,
			Title: "PRIVATE_FINDING_TITLE", Body: "PRIVATE_FINDING_BODY", Fix: "PRIVATE_FIX",
			Verdict: "confirmed", Sources: []string{"reviewer"}, Lenses: []string{"bugs"},
		}},
		Telemetry: &domain.RequestReviewTelemetry{
			Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceReport,
			DurationMS: &dur1, Tokens: &tok1,
		},
	})

	time.Sleep(2 * time.Millisecond)
	sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "review_action": domain.CardReviewActionRework, "expected_version": 4, "reason": "fix major",
	}, 200)
	var sha2 string
	runRecordedACPTurn(t, sf.store, proj, "sess-c3", "coord-prof", "codex", 300, 60, func() {
		sha2 = commitWorktreeFile(t, started.Workspace.Path, "f.txt", "v2\n", "v2")
		sf.call(dev, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "review_action": domain.CardReviewActionResubmit, "expected_version": 5, "revision": sha2,
		}, 200)
		sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/cards/"+card.ID+"/transition", uuid.NewV4().String(), map[string]any{
			"state": "review", "review_action": domain.CardReviewActionAccept, "expected_version": 6, "reason": "verified v2",
		}, 200)
	})

	sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/reviews", uuid.NewV4().String(), map[string]any{
		"revision": sha2, "verification": "PRIVATE_VERIF_R2",
		"card_versions": []string{card.ID + "@7"},
	}, 200)

	ec0, dur2, tok2 := 0, int64(2300), int64(6500)
	runRecordedReviewRound(t, sf.store, proj, store.ReviewFinish{
		State: domain.RequestReviewPassed, ExitCode: &ec0, GatePassed: true, GatingCount: 0,
		Sources: &domain.RequestReviewSources{Expected: 2, Reported: 2, Degraded: []string{}},
		Telemetry: &domain.RequestReviewTelemetry{
			Status: domain.RequestReviewTelemetryComplete, Source: domain.RequestReviewTelemetrySourceManifest,
			DurationMS: &dur2, Tokens: &tok2,
		},
	})

	time.Sleep(2 * time.Millisecond)
	runRecordedACPTurn(t, sf.store, proj, "sess-c4", "coord-prof", "codex", 50, 10, func() {
		sf.call(coord, "POST", "/acp/v1/requests/"+req.ID+"/close", uuid.NewV4().String(), map[string]any{
			"revision": sha2, "verification": "PRIVATE_CLOSE_VERIF", "summary": "PRIVATE_CLOSE_SUMMARY",
			"card_versions": []string{card.ID + "@7"},
		}, 200)
	})

	raw := sf.call(sf.owner, "GET", "/v1/stats/requests/"+req.ID+"/reviews", "", nil, 200)
	assertReviewStatsHTTPResult(t, raw, started.Workspace.Path)
}
