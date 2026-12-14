package api

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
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
	// Return to development and resubmit before completing so review_returns == 1.
	sf.call(coord, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "development", "expected_version": 3, "reason": "add missing newline",
	}, 200)
	sha2 := commitWorktreeFile(t, started.Workspace.Path, "done.txt", "second\n", "second revision")
	sf.call(dev, "POST", "/acp/v1/requests/"+sf.reqDone+"/cards/"+sf.cardDone+"/transition", uuid.NewV4().String(), map[string]any{
		"state": "review", "expected_version": 4, "revision": sha2,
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
		"state": "done", "expected_version": 5, "reason": "verified",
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

func TestStatsEndpointsContractAndProjections(t *testing.T) {
	sf := setupStatsFixture(t)
	assertProjectAndRequestStats(t, sf)
	assertCardAndAgentStats(t, sf)
}

func TestStatsEndpointsValidationAndAuthBoundaries(t *testing.T) {
	sf := setupStatsFixture(t)

	// Invalid queries, client as_of, malformed timestamps, inverted periods, and bad IDs.
	for _, path := range []string{
		"/v1/stats/projects/" + sf.project + "?as_of=" + sf.toTS,
		"/v1/stats/requests/" + sf.reqDone + "?as_of=" + sf.toTS,
		"/v1/stats/tasks/" + sf.cardDone + "?as_of=" + sf.toTS,
		"/v1/stats/agents?as_of=" + sf.toTS,
		"/v1/stats/projects/not-a-uuid",
		"/v1/stats/requests/00000000-0000-0000-0000-000000000000",
		"/v1/stats/tasks/" + sf.cardDone + "?request_id=bad",
		"/v1/stats/projects/" + sf.project + "?from=not-rfc3339",
		"/v1/stats/projects/" + sf.project + "?from=" + sf.toTS + "&to=" + sf.fromTS,
		"/v1/stats/projects/" + sf.project + "?from=" + sf.fromTS + "&from=" + sf.toTS,
		"/v1/stats/projects/" + sf.project + "?from=",
		"/v1/stats/projects/" + sf.project + "?unknown=1",
		"/v1/stats/projects/" + sf.project + "?from=" + sf.fromTS + ";to=" + sf.toTS,
		"/v1/stats/agents?role=owner",
		"/v1/stats/agents?adapter=claude",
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
