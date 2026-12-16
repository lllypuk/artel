package tui_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	_ "modernc.org/sqlite"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

const parityOwnerToken = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

// TestRequestReportRealSQLiteAndHTTPParity verifies end-to-end numerical parity
// between real SQLite-backed GET /v1/stats/requests/{id} + /reviews (the exact
// endpoints backing artelctl stats request and artelctl stats reviews) and the
// rendered "Время и ревью" screen in arteltui across:
//  1. Overlapping ACP turns, owner decision wait overlapping a blocked turn,
//     confirmed owner recovery, card review & rework returns, and 2 revmux rounds.
//  2. A completed request without reviews (review_required=false, 0 rounds).
//  3. A legacy/incomplete request (reconciled turn + pre-v21 round with unknown telemetry).
func TestRequestReportRealSQLiteAndHTTPParity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "artel.sqlite")
	st, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	base := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Second)
	revProjID := seedProject(t, db, "Проект с ревью", filepath.Join(dir, "repo-rev"), domain.ReviewModeRevmux, base)
	plainProjID := seedProject(t, db, "Проект без ревью", filepath.Join(dir, "repo-plain"), domain.ReviewModeCoordinator, base)

	revReqID := seedMultiRoundOverlapRequest(t, db, revProjID, base)
	noRevReqID := seedNoReviewRequest(t, db, plainProjID, base)
	legacyReqID := seedLegacyIncompleteRequest(t, db, revProjID, base)

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = api.Protect(parityOwnerToken, srv.Listener.Addr().String(), api.New(t.Context(), st))
	srv.Start()
	defer srv.Close()

	client, err := tui.NewClient(srv.URL, parityOwnerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	t.Run("overlap_wait_return_multi_round_cli_parity", func(t *testing.T) {
		checkMultiRoundOverlapParity(t, srv.URL, client, revReqID, base)
	})
	t.Run("no_review_variant_cli_parity", func(t *testing.T) {
		checkNoReviewParity(t, srv.URL, client, noRevReqID, base)
	})
	t.Run("legacy_incomplete_no_false_zeros", func(t *testing.T) {
		checkLegacyIncompleteParity(t, srv.URL, client, legacyReqID, base)
	})
}

func checkMultiRoundOverlapParity(t *testing.T, baseURL string, client *tui.Client, revReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+revReqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+revReqID+"/reviews", &cliRev)

	// Sanity-check that real SQLite actually produced overlapping turns and overlapping waits.
	if cliReq.Effort.Total.WallClockActiveMS == nil || cliReq.Effort.Total.TotalMS == nil {
		t.Fatalf("expected non-nil effort metrics: %+v", cliReq.Effort.Total)
	}
	if *cliReq.Effort.Total.WallClockActiveMS >= *cliReq.Effort.Total.TotalMS {
		t.Fatalf("expected real SQLite turn overlap (wall < total): wall=%d total=%d",
			*cliReq.Effort.Total.WallClockActiveMS, *cliReq.Effort.Total.TotalMS)
	}
	if cliReq.Waits.OverlapMS <= 0 {
		t.Fatalf("expected real SQLite wait/block overlap > 0, got %+v", cliReq.Waits)
	}

	rep := client.FetchRequestReport(t.Context(), revReqID, "Проект с ревью", "Сложный запрос с ревью")
	if rep.MetricsError != "" || rep.ReviewsError != "" {
		t.Fatalf("unexpected report errors: metrics=%q reviews=%q", rep.MetricsError, rep.ReviewsError)
	}

	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(12 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})

	// Must be explainable on a single 120x32 screen and match every CLI figure verbatim.
	lines := tui.RenderPlainLines(s, 120, 32, base.Add(12*time.Minute))
	plain := strings.Join(lines, "\n")
	flat := strings.Join(strings.Fields(plain), " ")

	wantWall := tui.FormatReportDurationMS(cliReq.Effort.Total.WallClockActiveMS)
	wantSum := tui.FormatReportDurationMS(cliReq.Effort.Total.TotalMS)
	wantLead := tui.FormatReportDurationMS(cliReq.Flow.LeadTimeMS)
	wantDecWait := tui.FormatReportDurationMS(&cliReq.Waits.OwnerDecisionWaitMS)
	wantBlkWait := tui.FormatReportDurationMS(&cliReq.Waits.BlockedMS)
	wantCombWait := tui.FormatReportDurationMS(&cliReq.Waits.CombinedHumanWaitMS)
	wantOverlap := tui.FormatReportDurationMS(&cliReq.Waits.OverlapMS)

	var betweenIv *store.RequestReviewACPInterval
	for i := range cliRev.ACP.Intervals {
		if cliRev.ACP.Intervals[i].Kind == store.ReviewIntervalBetweenReviews {
			betweenIv = &cliRev.ACP.Intervals[i]
			break
		}
	}
	if betweenIv == nil || betweenIv.Effort.Total.WallClockActiveMS == nil || betweenIv.Usage.TotalTokens.Total == nil {
		t.Fatalf("expected populated between_reviews interval in CLI report: %+v", cliRev.ACP.Intervals)
	}
	wantBetweenLine := fmt.Sprintf("Между раундами 1 и 2 (ACP): активно %s · ходов %d",
		tui.FormatReportDurationMS(betweenIv.Effort.Total.WallClockActiveMS), betweenIv.Usage.ACPTurns)
	wantBetweenTok := fmt.Sprintf("токены %d (%d/%d ход.)",
		*betweenIv.Usage.TotalTokens.Total, betweenIv.Usage.TotalTokens.ReportedTurns, betweenIv.Usage.TotalTokens.TotalTurns)

	for _, want := range []string{
		fmt.Sprintf("Общий срок: %s", wantLead),
		fmt.Sprintf("Активно ACP (без перекрытий): %s (сумма ходов: %s) · ходов ACP: %d", wantWall, wantSum, cliReq.Usage.ACPTurns),
		fmt.Sprintf("Ожидание: решения %s · блокировки %s · объединение (решения ∪ блокировки) %s · пересечение %s",
			wantDecWait, wantBlkWait, wantCombWait, wantOverlap),
		fmt.Sprintf("Токены ACP: %d (%d/%d ход.)", *cliReq.Usage.TotalTokens.Total, cliReq.Usage.TotalTokens.ReportedTurns, cliReq.Usage.TotalTokens.TotalTurns),
		fmt.Sprintf("Токены revmux (отдельно): %d (%d/%d раунд.)", *cliRev.Revmux.Tokens.Total, cliRev.Revmux.Tokens.ReportedRounds, cliRev.Revmux.Tokens.TotalRounds),
		fmt.Sprintf("отправок на ревью %d · возвратов с ревью %d · всего возвратов в разработку %d",
			cliReq.Quality.ReviewSubmissions, cliReq.Quality.ReviewReturns, cliReq.Quality.ReworkReturns),
		fmt.Sprintf("От имени владельца: решений %d (ответов %d, откр. %d) · сообщений %d · подтв. снятий блокировки %d",
			cliReq.Autonomy.OwnerDecisionsAsked, cliReq.Autonomy.OwnerDecisionsAnswered, cliReq.Autonomy.OwnerDecisionsOpenAtEnd,
			cliReq.Autonomy.OwnerMessages, cliReq.Autonomy.ConfirmedOperationalRecoveries),
		"До раунда 1 (ACP):",
		fmt.Sprintf("Раунд 1 (hybrid): есть замечания · блок. замечаний: %d · длит.: revmux %s",
			*cliRev.Rounds[0].GatingCount, tui.FormatReportDurationMS(cliRev.Rounds[0].Revmux.DurationMS)),
		fmt.Sprintf("токены revmux: %d", *cliRev.Rounds[0].Revmux.Tokens),
		wantBetweenLine,
		wantBetweenTok,
		fmt.Sprintf("Раунд 2 (hybrid-final): пройдено · блок. замечаний: %d · длит.: revmux %s",
			*cliRev.Rounds[1].GatingCount, tui.FormatReportDurationMS(cliRev.Rounds[1].Revmux.DurationMS)),
		fmt.Sprintf("токены revmux: %d", *cliRev.Rounds[1].Revmux.Tokens),
		"После раунда 2 (ACP):",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("parity mismatch: missing %q in rendered 120x32 report:\n%s", want, plain)
		}
	}

	// Verify strict chronological ordering of intervals and rounds on screen.
	orderedMarkers := []string{
		"До раунда 1 (ACP):",
		"Раунд 1 (hybrid):",
		wantBetweenLine,
		"Раунд 2 (hybrid-final):",
		"После раунда 2 (ACP):",
	}
	prevIdx := -1
	for _, marker := range orderedMarkers {
		idx := strings.Index(flat, marker)
		if idx <= prevIdx {
			t.Fatalf("chronological order broken at %q (idx=%d prev=%d):\n%s", marker, idx, prevIdx, plain)
		}
		prevIdx = idx
	}

	// Also verify ViewRequest summary uses wall_clock_active_ms matching CLI.
	reqDetail := client.FetchRequestDetail(t.Context(), revReqID, "Проект с ревью")
	sReq := tui.NewState(baseURL)
	sReq.Views = append(sReq.Views, tui.ViewFrame{Kind: tui.ViewRequest, Request: &reqDetail})
	reqPlain := strings.Join(tui.RenderPlainLines(sReq, 120, 30, base.Add(12*time.Minute)), "\n")
	wantSummaryActive := fmt.Sprintf("Активно ACP: %s (сумма ходов %s)", wantWall, wantSum)
	if !strings.Contains(reqPlain, wantSummaryActive) {
		t.Fatalf("ViewRequest summary must match CLI wall_clock_active_ms (%q):\n%s", wantSummaryActive, reqPlain)
	}
}

func checkNoReviewParity(t *testing.T, baseURL string, client *tui.Client, noRevReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+noRevReqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+noRevReqID+"/reviews", &cliRev)

	rep := client.FetchRequestReport(t.Context(), noRevReqID, "Проект без ревью", "Обычная задача")
	if rep.MetricsError != "" || rep.ReviewsError != "" {
		t.Fatalf("unexpected report errors: metrics=%q reviews=%q", rep.MetricsError, rep.ReviewsError)
	}
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})
	flat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s, 120, 30, base.Add(12*time.Minute)), "\n")), " ")

	for _, want := range []string{
		fmt.Sprintf("Общий срок: %s", tui.FormatReportDurationMS(cliReq.Flow.LeadTimeMS)),
		fmt.Sprintf("Токены ACP: %d (%d/%d ход.) · Токены revmux (отдельно): — (0 раундов)",
			*cliReq.Usage.TotalTokens.Total, cliReq.Usage.TotalTokens.ReportedTurns, cliReq.Usage.TotalTokens.TotalTurns),
		"Внешнее ревью: не требуется · раундов: 0",
		"Работа ACP (без ревью):",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("no-review parity mismatch: missing %q in:\n%s", want, flat)
		}
	}
}

func checkLegacyIncompleteParity(t *testing.T, baseURL string, client *tui.Client, legacyReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+legacyReqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+legacyReqID+"/reviews", &cliRev)

	if cliReq.Effort.Total.WallClockActiveMS != nil || cliRev.Rounds[0].Revmux.Status != domain.RequestReviewTelemetryUnknown {
		t.Fatalf("expected SQLite legacy/incomplete metrics: effort=%+v rev=%+v", cliReq.Effort.Total, cliRev.Rounds[0].Revmux)
	}

	rep := client.FetchRequestReport(t.Context(), legacyReqID, "Проект с ревью", "Старый запрос")
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestReport, Report: &rep})
	plain := strings.Join(tui.RenderPlainLines(s, 130, 32, base.Add(12*time.Minute)), "\n")
	flat := strings.Join(strings.Fields(plain), " ")

	for _, want := range []string{
		"Активно ACP (без перекрытий): н/д (неизв. ходов: 1)",
		"Токены ACP: н/д (0/1 ход.)",
		"Токены revmux (отдельно): н/д (0/1 раунд.)",
		"Раунд 1 (hybrid): пройдено · блок. замечаний: 0 · длит.: revmux н/д (неизв.), демон 4.2с, очередь 100мс · токены revmux: н/д",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("legacy/incomplete parity mismatch: missing %q in:\n%s", want, plain)
		}
	}
}

func fetchOwnerJSON(t *testing.T, url string, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+parityOwnerToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned HTTP %d", url, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func seedProject(t *testing.T, db *sql.DB, name, root string, mode domain.ReviewMode, ts time.Time) string {
	t.Helper()
	id := uuid.NewV4().String()
	rec, err := json.Marshal(domain.Project{
		ID: id, Name: name, RootPath: root, ReviewMode: mode,
		Version: 1, CreatedAt: ts.Format(time.RFC3339Nano), UpdatedAt: ts.Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO projects(id,root_path,archived,record,review_mode) VALUES(?,?,0,?,?)`,
		id, root, string(rec), string(mode)); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedRequestRecord(t *testing.T, db *sql.DB, projID, goal, state string, revReq bool, created, started, completed *time.Time) string {
	t.Helper()
	id := uuid.NewV4().String()
	req := domain.Request{
		ID: id, ProjectID: projID, Goal: goal, State: state,
		Coordinator: domain.Coordinator, ReviewRequired: revReq,
		CreatedAt: created.UTC().Format(time.RFC3339Nano),
	}
	if completed != nil {
		req.Result = &domain.RequestResult{
			Summary: "Готово", Verification: "make check",
			Revision:  "1111111111111111111111111111111111111111",
			CreatedAt: completed.UTC().Format(time.RFC3339Nano),
		}
	}
	rec, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	var startedStr any
	if started != nil {
		startedStr = started.UTC().Format(time.RFC3339Nano)
	}
	revFlag := 0
	if revReq {
		revFlag = 1
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO work_requests(id,project_id,record,started_at,review_required) VALUES(?,?,?,?,?)`,
		id, projID, string(rec), startedStr, revFlag); err != nil {
		t.Fatal(err)
	}
	return id
}

func seedCardAndTransitions(t *testing.T, db *sql.DB, reqID, title, finalState string, created time.Time, steps [][3]string) string {
	t.Helper()
	cardID := uuid.NewV4().String()
	cardRec, err := json.Marshal(domain.RequestCard{
		ID: cardID, RequestID: reqID, Title: title, Developer: cardID,
		DependsOn: []string{}, State: finalState, Version: int64(len(steps) + 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,?,?)`,
		cardID, reqID, string(cardRec), created.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	for i, st := range steps {
		trRec, err := json.Marshal(domain.CardTransition{
			RequestID: reqID, CardID: cardID,
			From: st[0], To: st[1], Version: int64(i + 2), Author: domain.Coordinator, CreatedAt: st[2],
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO request_transitions(request_id,card_id,record) VALUES(?,?,?)`,
			reqID, cardID, string(trRec)); err != nil {
			t.Fatal(err)
		}
	}
	return cardID
}

func seedTurn(t *testing.T, db *sql.DB, projID, reqID, participant, role string, cardID *string, claimed time.Time, ended, reconciled, unblocked *time.Time, blocked int, totalTokens *int64) {
	t.Helper()
	var endedStr, recStr, unblkStr, durMS, tokVal any
	outcome := "completed"
	var failKind any
	if ended != nil {
		endedStr = ended.UTC().Format(time.RFC3339Nano)
		durMS = ended.Sub(claimed).Milliseconds()
	} else if reconciled != nil {
		recStr = reconciled.UTC().Format(time.RFC3339Nano)
		outcome = "interrupted"
		failKind = "daemon_restart"
	}
	if blocked == 1 {
		outcome = "timeout"
		failKind = "timeout"
	}
	if unblocked != nil {
		unblkStr = unblocked.UTC().Format(time.RFC3339Nano)
	}
	if totalTokens != nil {
		tokVal = *totalTokens
	}
	var cardVal any
	if cardID != nil {
		cardVal = *cardID
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,
 claimed_at,prompt_started_at,ended_at,reconciled_at,duration_ms,
 outcome,failure_kind,blocked,unblocked_at,usage_total_tokens
) VALUES(?,?,?,?,?,?,'closed','running',?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), projID, reqID, participant, role, cardVal,
		claimed.UTC().Format(time.RFC3339Nano), claimed.UTC().Format(time.RFC3339Nano),
		endedStr, recStr, durMS, outcome, failKind, blocked, unblkStr, tokVal,
	); err != nil {
		t.Fatal(err)
	}
}

func seedReviewRound(t *testing.T, db *sql.DB, reqID string, round int, profile string, state domain.RequestReviewState, gating int, started, finished time.Time, revmuxDurMS, revmuxTokens *int64) {
	t.Helper()
	revID := uuid.NewV4().String()
	rv := domain.RequestReview{
		ID: revID, RequestID: reqID, Round: round, Cycle: 1,
		RevmuxTask: "artel-" + reqID[:8], RevmuxRun: fmt.Sprintf("%02d-run", round),
		Profile: profile, State: state,
		BaseRevision: "0000000000000000000000000000000000000001",
		HeadRevision: fmt.Sprintf("00000000000000000000000000000000000000%02d", round+1),
		Cards:        []domain.VerifiedCard{}, Findings: []domain.RequestReviewFinding{},
		GatePassed: state == domain.RequestReviewPassed, GatingCount: gating,
		CreatedAt:  started.Add(-100 * time.Millisecond).UTC().Format(time.RFC3339Nano),
		StartedAt:  started.UTC().Format(time.RFC3339Nano),
		FinishedAt: finished.UTC().Format(time.RFC3339Nano),
	}
	rec, err := json.Marshal(rv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_reviews(
 id,request_id,round,cycle,revmux_task,revmux_run,profile,state,
 base_revision,head_revision,cards_json,verification,retry_of,claim,record
) VALUES(?,?,?,?,?,?,?,?,?,?,'[]','make check','','',?)`,
		rv.ID, reqID, round, 1, rv.RevmuxTask, rv.RevmuxRun, profile, string(state),
		rv.BaseRevision, rv.HeadRevision, string(rec),
	); err != nil {
		t.Fatal(err)
	}
	if revmuxDurMS != nil && revmuxTokens != nil {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO request_review_metrics(
 review_id,request_id,round,cycle,revmux_task,revmux_run,base_revision,head_revision,
 telemetry_status,telemetry_source,revmux_started_at,revmux_finished_at,duration_ms,tokens,recorded_at
) VALUES(?,?,?,?,?,?,?,?,'complete','report',?,?,?,?,?)`,
			rv.ID, reqID, round, 1, rv.RevmuxTask, rv.RevmuxRun, rv.BaseRevision, rv.HeadRevision,
			started.UTC().Format(time.RFC3339Nano), finished.UTC().Format(time.RFC3339Nano),
			*revmuxDurMS, *revmuxTokens, finished.UTC().Format(time.RFC3339Nano),
		); err != nil {
			t.Fatal(err)
		}
	}
}

func seedMultiRoundOverlapRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(10 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Сложный запрос с ревью", "done", true, &base, &started, &completed)

	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }
	cardID := seedCardAndTransitions(t, db, reqID, "Карточка 1", "done", base.Add(15*time.Second), [][3]string{
		{"planned", "development", fmtTS(30 * time.Second)},
		{"development", "review", fmtTS(90 * time.Second)},
		{"review", "development", fmtTS(100 * time.Second)}, // review_return + rework_return
		{"development", "review", fmtTS(4 * time.Minute)},
		{"review", "done", fmtTS(4*time.Minute + 30*time.Second)},
		{"done", "development", fmtTS(5*time.Minute + 30*time.Second)}, // rework_return after Round 1 failed
		{"development", "review", fmtTS(7 * time.Minute)},
		{"review", "done", fmtTS(7*time.Minute + 30*time.Second)},
	})

	// Overlapping ACP turns before Round 1: coordinator [10s..70s] + developer [40s..130s] -> 30s overlap.
	t1End := base.Add(70 * time.Second)
	t2End := base.Add(130 * time.Second)
	tok1, tok2 := int64(3000), int64(9000)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(10*time.Second), &t1End, nil, nil, 0, &tok1)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(40*time.Second), &t2End, nil, nil, 0, &tok2)

	// Decision wait [2m..4m] overlapping blocked turn [2m20s..3m50s] + confirmed owner unblock message.
	decRec, err := json.Marshal(domain.RequestDecision{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.Coordinator,
		Question: "Подход?", Scope: "UI", Options: []string{"A", "B"}, Recommendation: "A",
		Choice: "A", CreatedAt: fmtTS(2 * time.Minute), AnsweredAt: fmtTS(4 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
		uuid.NewV4().String(), reqID, string(decRec)); err != nil {
		t.Fatal(err)
	}
	t3End := base.Add(2*time.Minute + 20*time.Second)
	t3Unblk := base.Add(3*time.Minute + 50*time.Second)
	tok3 := int64(1000)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(2*time.Minute+10*time.Second), &t3End, nil, &t3Unblk, 1, &tok3)

	msgRec, err := json.Marshal(domain.ChannelMessage{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.RequestOwner,
		Recipient: cardID, Text: "Продолжай", CreatedAt: fmtTS(3*time.Minute + 50*time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_channel(id,request_id,record,released_block) VALUES(?,?,?,1)`,
		uuid.NewV4().String(), reqID, string(msgRec)); err != nil {
		t.Fatal(err)
	}

	// Round 1 (failed, 2 gating), dev work between rounds, Round 2 (passed, 0 gating), coordinator close.
	d1, tk1 := int64(4100), int64(12000)
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewFailed, 2,
		base.Add(5*time.Minute), base.Add(5*time.Minute+4200*time.Millisecond), &d1, &tk1)

	t4End := base.Add(7 * time.Minute)
	tok4 := int64(8000)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(6*time.Minute), &t4End, nil, nil, 0, &tok4)

	d2, tk2 := int64(2300), int64(6500)
	seedReviewRound(t, db, reqID, 2, "hybrid-final", domain.RequestReviewPassed, 0,
		base.Add(8*time.Minute), base.Add(8*time.Minute+2400*time.Millisecond), &d2, &tk2)

	t5End := base.Add(9*time.Minute + 15*time.Second)
	tok5 := int64(2000)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(9*time.Minute), &t5End, nil, nil, 0, &tok5)
	return reqID
}

func seedNoReviewRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(50 * time.Second)
	reqID := seedRequestRecord(t, db, projID, "Обычная задача", "done", false, &base, &started, &completed)
	t1End := base.Add(25 * time.Second)
	t2End := base.Add(45 * time.Second)
	tok1, tok2 := int64(1500), int64(2700)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(5*time.Second), &t1End, nil, nil, 0, &tok1)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(30*time.Second), &t2End, nil, nil, 0, &tok2)
	return reqID
}

func seedLegacyIncompleteRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(3 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Старый запрос", "done", true, &base, &started, &completed)
	recAt := base.Add(1 * time.Minute)
	// Reconciled turn: ended_at=nil, duration_ms=nil, total_tokens=nil.
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(10*time.Second), nil, &recAt, nil, 0, nil)
	// Legacy pre-v21 round: no request_review_metrics row -> status "unknown", duration_ms=nil, tokens=nil.
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewPassed, 0,
		base.Add(2*time.Minute), base.Add(2*time.Minute+4200*time.Millisecond), nil, nil)
	return reqID
}
