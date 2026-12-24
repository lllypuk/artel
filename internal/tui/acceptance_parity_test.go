package tui_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/localtest"

	_ "modernc.org/sqlite"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

// TestRequestAcceptanceRealSQLiteAndCLIParity verifies end-to-end numerical and
// semantic parity between real SQLite-backed GET /v1/stats/requests/{id},
// GET /v1/stats/requests/{id}/reviews (the exact endpoints backing artelctl
// stats request and artelctl stats reviews), and bounded card/transition/
// decision history against the rendered "Приёмка и помощь" screen in arteltui.
//
// Observable failures protected:
//   - An active/blocked request with recorded external_completion hides the
//     active blocker, omits claimed SHA / assistance_source / server recorded_at,
//     or presents external_completion as proof of delivery or autonomous acceptance.
//   - A completed request without recorded owner help conflates automatic setup
//     retries with owner help, or presents missing external_completion as proof
//     of zero external assistance.
//   - Coordinator mode (review_required=false, 0 rounds) looks like a failed or
//     missing revmux, or post-review returns from testing are miscounted as
//     reopens from done.
//   - An unfinished/incomplete request renders unknown block intervals or nil
//     completion autonomy flags as 0 or "да".
//
// Coverage gap:
//   - Existing report_parity_test.go, card_compare_parity_test.go, and
//     agent_compare_parity_test.go do not verify external_completion,
//     simultaneous active block + external completion, exact reopen vs
//     testing-return separation, coordinator-mode final review verdict, or
//     completed_without_recorded_owner_help on ViewRequestAcceptance.
func TestRequestAcceptanceRealSQLiteAndCLIParity(t *testing.T) {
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

	base := time.Now().UTC().Add(-25 * time.Minute).Truncate(time.Second)
	revProjID := seedProject(t, db, "Проект ревью", filepath.Join(dir, "repo-acc-rev"), domain.ReviewModeRevmux, base)
	coordProjID := seedProject(t, db, "Проект координатора", filepath.Join(dir, "repo-acc-coord"), domain.ReviewModeCoordinator, base)

	blockedExtReqID, extSHA := seedBlockedExternalCompletionRequest(t, st, db, revProjID, base)
	cleanAutoReqID := seedDoneWithoutRecordedOwnerHelpRequest(t, db, revProjID, base)
	coordModeReqID := seedCoordinatorModeReopenVsTestingRequest(t, db, coordProjID, base)
	incompleteReqID := seedUnfinishedIncompleteAcceptanceRequest(t, db, revProjID, base)

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = api.Protect(parityOwnerToken, srv.Listener.Addr().String(), api.New(t.Context(), st))
	localtest.Start(t, srv)
	defer srv.Close()

	client, err := tui.NewClient(localtest.Daemon(t, srv.URL), parityOwnerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	t.Run("blocked_request_with_external_completion_cli_parity", func(t *testing.T) {
		checkBlockedExternalCompletionParity(t, srv.URL, client, blockedExtReqID, extSHA, base)
	})
	t.Run("done_without_recorded_owner_help_cli_parity", func(t *testing.T) {
		checkDoneWithoutRecordedOwnerHelpParity(t, srv.URL, client, cleanAutoReqID, base)
	})
	t.Run("coordinator_mode_reopen_vs_testing_return_parity", func(t *testing.T) {
		checkCoordinatorModeReopenParity(t, srv.URL, client, coordModeReqID, base)
	})
	t.Run("unfinished_incomplete_no_false_zeros_parity", func(t *testing.T) {
		checkUnfinishedIncompleteAcceptanceParity(t, srv.URL, client, incompleteReqID, base)
	})
	t.Run("external_closure_in_completed_feed_and_detail", func(t *testing.T) {
		checkExternalClosureRendering(t, st, db, client, revProjID, blockedExtReqID, extSHA)
	})
	t.Run("review_flow_two_returns_reverify_and_testing_rework_cli_parity", func(t *testing.T) {
		rfReqID := seedReviewFlowAcceptanceParityRequest(t, db, coordProjID, base)
		checkReviewFlowAcceptanceParity(t, srv.URL, client, rfReqID, base)
	})
	t.Run("review_flow_passed_revmux_before_close_after_close_and_post_round_rework_parity", func(t *testing.T) {
		checkReviewFlowPassedRevmuxChronologyParity(t, db, srv.URL, client, revProjID, base)
	})
}

func checkExternalClosureRendering(t *testing.T, st *store.Store, db *sql.DB, client *tui.Client, projectID, requestID, revision string) {
	t.Helper()
	eventID := uuid.NewV4().String()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_events(event_id,request_id,project_id,kind,occurred_at,record)
 VALUES(?,?,?,'work_blocked',?,'{"block_source":"acp","participant":"coordinator"}')`,
		eventID, requestID, projectID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	const reason = "Доработка завершена вне Артели"
	if _, err := st.CloseExternalRequest(t.Context(), requestID, uuid.NewV4().String(), store.CloseExternalRequestInput{
		Reason: reason, Revision: revision, BlockEventID: eventID,
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := client.FetchOverview(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, row := range snapshot.DoneRequests {
		if row.RequestID == requestID {
			found = row.State == domain.RequestClosedExternal && row.DisplayState == "Закрыт владельцем"
		}
	}
	if !found {
		t.Fatalf("closure missing in completed feed: %+v", snapshot.DoneRequests)
	}
	detail := client.FetchRequestDetail(t.Context(), requestID, "Проект ревью")
	if detail.LoadError != "" || detail.MetricsFailed || detail.ReviewsFailed || len(detail.Reviews) != 1 {
		t.Fatalf("closure detail or review history unavailable: %+v", detail)
	}
	s := tui.NewState("")
	s.ApplySnapshot(snapshot, nil)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequest, Request: &detail})
	rendered := strings.Join(tui.RenderPlainLines(s, 140, 80, time.Now()), "\n")
	for _, want := range []string{"закрыт владельцем после внешнего завершения", reason, revision} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("closure detail missing %q in:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "Требует внимания") || strings.Contains(rendered, "Проверенная ревизия") {
		t.Fatalf("closure rendered as current work or verified result:\n%s", rendered)
	}
}

func seedBlockedExternalCompletionRequest(t *testing.T, st *store.Store, db *sql.DB, projID string, base time.Time) (reqID, extSHA string) {
	t.Helper()
	started := base.Add(10 * time.Second)
	reqID = seedRequestRecord(t, db, projID, "Заблокированный запрос с внешней доводкой", "in_progress", true, &base, &started, nil)
	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }

	// Card 1: accepted on 1st pass.
	seedCardAndTransitions(t, db, reqID, "Карточка первого прохода", "done", base.Add(15*time.Second), [][3]string{
		{"planned", "development", fmtTS(20 * time.Second)},
		{"development", "review", fmtTS(90 * time.Second)},
		{"review", "done", fmtTS(110 * time.Second)},
	})
	// Card 2: 1 review return + 1 reopen from done -> currently in development.
	card2 := seedCardAndTransitions(t, db, reqID, "Карточка с возвратом и переоткрытием", "development", base.Add(15*time.Second), [][3]string{
		{"planned", "development", fmtTS(25 * time.Second)},
		{"development", "review", fmtTS(2 * time.Minute)},
		{"review", "development", fmtTS(2*time.Minute + 20*time.Second)},
		{"development", "review", fmtTS(4 * time.Minute)},
		{"review", "done", fmtTS(4*time.Minute + 20*time.Second)},
		{"done", "development", fmtTS(6 * time.Minute)},
	})

	// 1 automatic setup retry on coordinator + 1 blocked & owner-unblocked turn on card2.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: domain.Coordinator, role: domain.Coordinator,
		phase: "setup", claimed: base.Add(10 * time.Second), ended: tp(base.Add(14 * time.Second)),
		outcome: "failed_start", failureKind: "spawn", recoveryMode: store.ACPRecoveryModeSetupRetry,
		adapter: "codex", profileKey: "coord-codex", model: "gpt-5.4",
	})
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card2, role: "developer", cardID: &card2,
		phase: "running", claimed: base.Add(3 * time.Minute), promptStarted: tp(base.Add(3*time.Minute + 2*time.Second)),
		ended: tp(base.Add(3*time.Minute + 30*time.Second)), outcome: "timeout", failureKind: "timeout",
		blocked: 1, unblocked: tp(base.Add(3*time.Minute + 50*time.Second)), recoveryMode: store.ACPRecoveryModeOwnerUnblock,
		adapter: "agy", profileKey: "dev-agy", model: "gemini-pro",
	})
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card2, role: "developer", cardID: &card2,
		phase: "running", claimed: base.Add(3*time.Minute + 55*time.Second), promptStarted: tp(base.Add(3*time.Minute + 57*time.Second)),
		ended: tp(base.Add(4*time.Minute + 10*time.Second)), outcome: "completed",
		adapter: "agy", profileKey: "dev-agy", model: "gemini-pro",
	})

	// Owner-authenticated decision (answered) + owner channel recovery message (released_block=1) + other owner message.
	decRec, err := json.Marshal(domain.RequestDecision{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.Coordinator,
		Question: "Сохранять прежний формат?", Scope: "Вывод",
		Options: []string{"Да", "Нет"}, Recommendation: "Да", Choice: "Да",
		CreatedAt: fmtTS(2*time.Minute + 30*time.Second), AnsweredAt: fmtTS(2*time.Minute + 50*time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
		uuid.NewV4().String(), reqID, string(decRec)); err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		text     string
		released int
		at       time.Duration
	}{
		{"Снимаю блокировку", 1, 3*time.Minute + 50*time.Second},
		{"Уточнение по задаче", 0, 4*time.Minute + 5*time.Second},
	} {
		msgRec, err := json.Marshal(domain.ChannelMessage{
			ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.RequestOwner,
			Recipient: card2, Text: m.text, CreatedAt: fmtTS(m.at),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO request_channel(id,request_id,record,released_block) VALUES(?,?,?,?)`,
			uuid.NewV4().String(), reqID, string(msgRec), m.released); err != nil {
			t.Fatal(err)
		}
	}

	// Failed revmux round + active blocker on coordinator (remains blocked even after external_completion!).
	revDur, revTok := int64(5100), int64(18000)
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewFailed, 2,
		base.Add(5*time.Minute), base.Add(5*time.Minute+5200*time.Millisecond), &revDur, &revTok)

	// Seed an active blocked assignment in request_assignments + matching blocked turn without unblocked_at.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: domain.Coordinator, role: domain.Coordinator,
		phase: "running", claimed: base.Add(7 * time.Minute), promptStarted: tp(base.Add(7*time.Minute + 1*time.Second)),
		ended: tp(base.Add(7*time.Minute + 20*time.Second)), outcome: "timeout", failureKind: "timeout",
		blocked: 1, adapter: "codex", profileKey: "coord-codex", model: "gpt-5.4",
	})
	if _, err := db.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,phase) VALUES(?,?,'blocked')`,
		reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}

	// Record real external_completion through store.RecordExternalCompletion.
	extSHA = "0123456789abcdef0123456789abcdef01234567"
	src := string(domain.ExternalAssistanceInitiatorAgent)
	if _, err := st.RecordExternalCompletion(t.Context(), reqID, uuid.NewV4().String(), store.RecordExternalCompletionInput{
		Revision:         extSHA,
		AssistanceSource: &src,
	}); err != nil {
		t.Fatal(err)
	}
	return reqID, extSHA
}

func checkBlockedExternalCompletionParity(t *testing.T, baseURL string, client *tui.Client, reqID, extSHA string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID+"/reviews", &cliRev)

	if cliReq.Flow.State != "in_progress" || len(cliReq.Live.Blocked) != 1 || cliReq.ExternalCompletion == nil {
		t.Fatalf("SQLite fixture must be active+blocked with external_completion: flow=%+v blocked=%d ext=%+v",
			cliReq.Flow.State, len(cliReq.Live.Blocked), cliReq.ExternalCompletion)
	}
	if cliReq.Autonomy.CompletedWithoutRecordedOwnerHelp != nil {
		t.Fatalf("unfinished request must have nil completed_without_recorded_owner_help, got %+v", cliReq.Autonomy.CompletedWithoutRecordedOwnerHelp)
	}

	acc := client.FetchRequestAcceptance(t.Context(), reqID, "Проект ревью", "Заблокированный запрос с внешней доводкой")
	if acc.MetricsError != "" || acc.MetricsAcceptanceError != "" || acc.ReviewsError != "" ||
		acc.CardsError != "" || acc.TransitionsError != "" || acc.DecisionsError != "" {
		t.Fatalf("unexpected acceptance fetch errors: %+v", acc)
	}

	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(20 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &acc})

	lines := tui.RenderPlainLines(s, 140, 100, base.Add(20*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")

	for _, want := range []string{
		"ПРИЁМКА И ПОМОЩЬ",
		"Запрос заблокирован в Artel (состояние: в работе · активных блокировок: 1 · открытых решений: 0)",
		"Блокировка [коорд] таймаут хода агента (исход=timeout, сбой=timeout",
		"Зафиксирована доводка вне Artel (external_completion), но запрос остаётся заблокированным",
		"Приняты с 1-го раза: 1/1 (100.0%) · готово карточек: 1 · открыто: 1",
		fmt.Sprintf("Отправок на ревью: %d · возвратов с ревью: %d · всего возвратов в разработку: %d",
			cliReq.Quality.ReviewSubmissions, cliReq.Quality.ReviewReturns, cliReq.Quality.ReworkReturns),
		"Переоткрытия (из «готова»): 1",
		"Карточка с возвратом и переоткрытием [разработка]: возвратов с ревью 1 · переоткрытий 1 · всего возвратов в разработку 2 · отправок на ревью 2",
		"Режим ревью: обязательный revmux",
		"Итоговый revmux: не пройден — есть блокирующие замечания (раунд 1 из 1, профиль hybrid, блок. замечаний: 2)",
		"Завершён без зарегистрированной помощи (в Artel): н/д (запрос не завершён)",
		"Решения с правами владельца: запрошено 1 · с ответом 1 · открыто 0",
		"Ответы на решения записываются токеном с правами владельца и не доказывают участие человека.",
		"[ответ записан с правами владельца] Вывод: Сохранять прежний формат? (автор: коорд)",
		"Сообщения с правами владельца (канал): всего 2 · подтв. снятий блокировки 1 · прочих 1",
		"Подтверждённые восстановления ходов ACP (с правами владельца): разблокировок ходов 1 · повт. ходов после разблокировки 1",
		"Автоматические повторы демона (отдельно от помощи владельца): автоповторы подготовки 1 · автоперепостановки после перезапуска 0",
		"Статус записи: зарегистрирована (результат доведён вне Artel)",
		fmt.Sprintf("Заявленный SHA: %s (не проверен в Git и не доказывает поставку или приёмку)", extSHA),
		"Заявленный источник помощи: агент-инициатор (заявлено, initiator_agent)",
		fmt.Sprintf("Время записи (сервер): %s", cliReq.ExternalCompletion.Observed.RecordedAt),
		"Полномочия записи (сервер): owner (права владельца; участие человека не доказано)",
		"Запрос остаётся в состоянии «в работе» (активных блокировок: 1): запись external_completion не закрывает запрос, не снимает блокировку и не является доказательством поставки или автономной приёмки.",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("blocked+external_completion parity missing %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

func seedDoneWithoutRecordedOwnerHelpRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(8 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Завершён без зарегистрированной помощи", "done", true, &base, &started, &completed)
	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }

	card1 := seedCardAndTransitions(t, db, reqID, "Автономная карточка 1", "done", base.Add(15*time.Second), [][3]string{
		{"planned", "development", fmtTS(20 * time.Second)},
		{"development", "review", fmtTS(2 * time.Minute)},
		{"review", "done", fmtTS(2*time.Minute + 20*time.Second)},
	})
	seedCardAndTransitions(t, db, reqID, "Автономная карточка 2", "done", base.Add(15*time.Second), [][3]string{
		{"planned", "development", fmtTS(2*time.Minute + 30*time.Second)},
		{"development", "review", fmtTS(4 * time.Minute)},
		{"review", "done", fmtTS(4*time.Minute + 20*time.Second)},
	})

	// 1 automatic setup retry (must be shown separately and NOT count as owner help).
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "setup", claimed: base.Add(22 * time.Second), ended: tp(base.Add(26 * time.Second)),
		outcome: "failed_start", failureKind: "spawn", recoveryMode: store.ACPRecoveryModeSetupRetry,
		adapter: "agy", profileKey: "dev-agy", model: "gemini-pro",
	})
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "running", claimed: base.Add(30 * time.Second), promptStarted: tp(base.Add(32 * time.Second)),
		ended: tp(base.Add(2 * time.Minute)), outcome: "completed",
		adapter: "agy", profileKey: "dev-agy", model: "gemini-pro",
	})

	revDur, revTok := int64(3200), int64(9000)
	seedReviewRound(t, db, reqID, 1, "hybrid-final", domain.RequestReviewPassed, 0,
		base.Add(6*time.Minute), base.Add(6*time.Minute+3300*time.Millisecond), &revDur, &revTok)
	return reqID
}

func checkDoneWithoutRecordedOwnerHelpParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	if cliReq.Autonomy.CompletedWithoutRecordedOwnerHelp == nil || !*cliReq.Autonomy.CompletedWithoutRecordedOwnerHelp {
		t.Fatalf("expected completed_without_recorded_owner_help=true from SQLite, got %+v", cliReq.Autonomy)
	}
	if cliReq.ExternalCompletion != nil {
		t.Fatalf("expected nil external_completion, got %+v", cliReq.ExternalCompletion)
	}

	acc := client.FetchRequestAcceptance(t.Context(), reqID, "Проект ревью", "Завершён без зарегистрированной помощи")
	if acc.MetricsError != "" || acc.ReviewsError != "" || acc.CardsError != "" || acc.TransitionsError != "" || acc.DecisionsError != "" {
		t.Fatalf("unexpected errors: %+v", acc)
	}

	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(20 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &acc})

	lines := tui.RenderPlainLines(s, 140, 80, base.Add(20*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")

	for _, want := range []string{
		"Состояние в Artel: завершён · активных блокировок: 0 · открытых решений: 0",
		"Приняты с 1-го раза: 2/2 (100.0%) · готово карточек: 2",
		"Отправок на ревью: 2 · возвратов с ревью: 0 · всего возвратов в разработку: 0",
		"Переоткрытия (из «готова»): 0",
		"Карточек с возвратами с ревью или переоткрытиями нет.",
		"Режим ревью: обязательный revmux",
		"Итоговый revmux: пройден (раунд 1 из 1, профиль hybrid-final, блок. замечаний: 0)",
		"Завершён без зарегистрированной помощи (в Artel): да (без решений: да, без подтв. снятий блокировки: да; внешнее участие вне Artel не исключается)",
		"Решения с правами владельца: запрошено 0 · с ответом 0 · открыто 0",
		"Сообщения с правами владельца (канал): всего 0 · подтв. снятий блокировки 0 · прочих 0",
		"Подтверждённые восстановления ходов ACP (с правами владельца): разблокировок ходов 0 · повт. ходов после разблокировки 0",
		"Автоматические повторы демона (отдельно от помощи владельца): автоповторы подготовки 1 · автоперепостановки после перезапуска 0",
		"Статус записи: не зарегистрирована (отсутствие записи в Artel не доказывает отсутствие внешней помощи).",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("done-without-help parity missing %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

func seedCoordinatorModeReopenVsTestingRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(10 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Режим coordinator с переоткрытием и возвратом из testing", "done", false, &base, &started, &completed)
	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }

	// Card A: 1st-pass accepted.
	seedCardAndTransitions(t, db, reqID, "Карточка чистая", "done", base.Add(10*time.Second), [][3]string{
		{"planned", "development", fmtTS(15 * time.Second)},
		{"development", "review", fmtTS(60 * time.Second)},
		{"review", "done", fmtTS(70 * time.Second)},
	})
	// Card B: returned from testing (NOT a reopen from done!) and then accepted.
	seedCardAndTransitions(t, db, reqID, "Карточка с возвратом из проверки", "done", base.Add(10*time.Second), [][3]string{
		{"planned", "development", fmtTS(80 * time.Second)},
		{"development", "review", fmtTS(2 * time.Minute)},
		{"review", "testing", fmtTS(2*time.Minute + 10*time.Second)},
		{"testing", "development", fmtTS(2*time.Minute + 30*time.Second)},
		{"development", "review", fmtTS(3 * time.Minute)},
		{"review", "done", fmtTS(3*time.Minute + 15*time.Second)},
	})
	// Card C: reopened from done once.
	seedCardAndTransitions(t, db, reqID, "Карточка переоткрытая", "done", base.Add(10*time.Second), [][3]string{
		{"planned", "development", fmtTS(4 * time.Minute)},
		{"development", "review", fmtTS(5 * time.Minute)},
		{"review", "done", fmtTS(5*time.Minute + 10*time.Second)},
		{"done", "development", fmtTS(6 * time.Minute)},
		{"development", "review", fmtTS(7 * time.Minute)},
		{"review", "done", fmtTS(7*time.Minute + 10*time.Second)},
	})
	return reqID
}

func checkCoordinatorModeReopenParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID+"/reviews", &cliRev)

	if cliRev.ReviewRequired || cliRev.Revmux.TotalRounds != 0 {
		t.Fatalf("expected coordinator mode without revmux, got %+v", cliRev)
	}
	if cliReq.Quality.ReworkReturns != 2 || cliReq.Quality.ReviewReturns != 0 {
		t.Fatalf("expected 2 post-review rework returns (1 testing + 1 reopen), got %+v", cliReq.Quality)
	}

	acc := client.FetchRequestAcceptance(t.Context(), reqID, "Проект координатора", "Режим coordinator с переоткрытием и возвратом из testing")
	if acc.MetricsError != "" || acc.ReviewsError != "" || acc.CardsError != "" || acc.TransitionsError != "" {
		t.Fatalf("unexpected errors: %+v", acc)
	}

	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &acc})
	lines := tui.RenderPlainLines(s, 140, 80, base.Add(20*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")

	for _, want := range []string{
		"Приняты с 1-го раза: 1/3 (33.3%) · готово карточек: 3",
		"Переоткрытия (из «готова»): 1 · возвратов после ревью из др. стадий: 1",
		"Карточка с возвратом из проверки [готова]: возвратов с ревью 0 · переоткрытий 0 (из др. стадий: 1) · всего возвратов в разработку 1",
		"Карточка переоткрытая [готова]: возвратов с ревью 0 · переоткрытий 1 · всего возвратов в разработку 1",
		"Режим ревью: coordinator (обязательный revmux не требуется)",
		"Итоговый revmux: не требовался (раундов: 0; приёмка на уровне карточек и закрытия координатором)",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("coordinator-mode parity missing %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

func seedUnfinishedIncompleteAcceptanceRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(1 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Незавершённый с неизвестным интервалом блокировки", "in_progress", true, &base, &started, nil)
	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }

	// Open unanswered decision.
	decRec, err := json.Marshal(domain.RequestDecision{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.Coordinator,
		Question: "Уточнить политику?", Scope: "Политика",
		Options: []string{"A", "B"}, Recommendation: "A",
		CreatedAt: fmtTS(2 * time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
		uuid.NewV4().String(), reqID, string(decRec)); err != nil {
		t.Fatal(err)
	}

	// Blocked assignment without a matching blocked turn -> unknown_block_intervals=1!
	if _, err := db.ExecContext(t.Context(), `INSERT INTO acp_assignments(request_id,participant,phase) VALUES(?,?,'blocked')`,
		reqID, domain.Coordinator); err != nil {
		t.Fatal(err)
	}
	return reqID
}

func checkUnfinishedIncompleteAcceptanceParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	if cliReq.Waits.UnknownBlockIntervals != 1 || cliReq.Autonomy.OwnerDecisionsOpenAtEnd != 1 {
		t.Fatalf("expected unknown_block_intervals=1 and open decision=1, got waits=%+v aut=%+v", cliReq.Waits, cliReq.Autonomy)
	}

	acc := client.FetchRequestAcceptance(t.Context(), reqID, "Проект ревью", "Незавершённый с неизвестным интервалом блокировки")
	if acc.MetricsError != "" || acc.ReviewsError != "" || acc.DecisionsError != "" {
		t.Fatalf("unexpected errors: %+v", acc)
	}

	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &acc})
	lines := tui.RenderPlainLines(s, 140, 80, base.Add(10*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")

	for _, want := range []string{
		"Запрос заблокирован в Artel (состояние: в работе · активных блокировок: 1 · открытых решений: 1)",
		"Запрос не завершён (в работе): показатели приёмки и автономности предварительные (на момент снимка).",
		"Приняты с 1-го раза: — (0 завершённых с этапом ревью)",
		"Итоговый revmux: ещё не запускался (раундов: 0)",
		"Завершён без зарегистрированной помощи (в Artel): н/д (запрос не завершён)",
		"[ждёт ответа] Политика: Уточнить политику? (автор: коорд)",
		"Ожидание блокировок: н/д (неизв. интервалов: 1)",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("unfinished-incomplete parity missing %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	for _, forbid := range []string{
		"Ожидание блокировок: 0с",
		"Завершён без зарегистрированной помощи (в Artel): да",
	} {
		if strings.Contains(flat, forbid) {
			t.Errorf("unfinished-incomplete must not fabricate %q:\n%s", forbid, strings.Join(lines, "\n"))
		}
	}
}

func seedReviewFlowAcceptanceParityRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(10 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Приёмка review_flow_v1 с двумя возвратами", "done", false, &base, &started, &completed)
	if _, err := db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?`, domain.RequestProtocolReviewFlow, reqID); err != nil {
		t.Fatal(err)
	}
	shaA1 := strings.Repeat("1", 40)
	shaA2 := strings.Repeat("2", 40)
	shaA3 := strings.Repeat("3", 40)
	shaB1 := strings.Repeat("4", 40)
	shaC1 := strings.Repeat("5", 40)
	shaC2 := strings.Repeat("6", 40)

	cCreated := base.Add(10 * time.Second)
	// Card A: 2 returns from review + 2 resubmissions -> 3 submissions, 2 review returns, 2 rework returns, 1 completion.
	cardA := seedCardWithSteps(t, db, reqID, "Карточка А (2 возврата)", "done", nil, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(20 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano), rev: shaA1, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionRework, createdAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Замечание 1"},
		{from: "review", to: "review", action: domain.CardTransitionActionResubmit, createdAt: base.Add(3 * time.Minute).Format(time.RFC3339Nano), rev: shaA2, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), rev: shaA2, author: domain.Coordinator, reason: "Принята 1"},
		{from: "review", to: "review", action: domain.CardTransitionActionRework, createdAt: base.Add(5 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Замечание 2"},
		{from: "review", to: "review", action: domain.CardTransitionActionResubmit, createdAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), rev: shaA3, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(7 * time.Minute).Format(time.RFC3339Nano), rev: shaA3, author: domain.Coordinator, reason: "Принята 2"},
		{from: "review", to: "done", action: domain.CardTransitionActionCloseDone, createdAt: completed.Format(time.RFC3339Nano), rev: shaA3, author: domain.Coordinator, reason: "Закрыто"},
	})
	// Card B: depends on A; invalidated once and re-accepted -> 1 submission, 0 returns!
	_ = seedCardWithSteps(t, db, reqID, "Карточка Б (зависимая)", "done", []string{cardA}, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(4*time.Minute + 10*time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(4*time.Minute + 30*time.Second).Format(time.RFC3339Nano), rev: shaB1, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(4*time.Minute + 40*time.Second).Format(time.RFC3339Nano), rev: shaB1, author: domain.Coordinator, reason: "Принята Б"},
		{from: "review", to: "review", action: domain.CardTransitionActionDependencyInvalidated, createdAt: base.Add(5 * time.Minute).Format(time.RFC3339Nano), rev: shaB1, author: domain.Coordinator, reason: "Отзыв А"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(8 * time.Minute).Format(time.RFC3339Nano), rev: shaB1, author: domain.Coordinator, reason: "Повторно принята Б"},
		{from: "review", to: "done", action: domain.CardTransitionActionCloseDone, createdAt: completed.Format(time.RFC3339Nano), rev: shaB1, author: domain.Coordinator, reason: "Закрыто"},
	})
	// Card C: rework from testing -> ReworkReturns=1, ReviewReturns=0, OtherPostReview=1, Reopens=0!
	_ = seedCardWithSteps(t, db, reqID, "Карточка В (возврат с проверки)", "done", nil, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(30 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(1*time.Minute + 30*time.Second).Format(time.RFC3339Nano), rev: shaC1, author: "dev"},
		{from: "review", to: "testing", action: domain.CardTransitionActionStageAdvance, createdAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), rev: shaC1, author: domain.Coordinator, reason: "На проверку"},
		{from: "testing", to: "testing", action: domain.CardTransitionActionRework, createdAt: base.Add(3 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Дефект на проверке"},
		{from: "testing", to: "testing", action: domain.CardTransitionActionResubmit, createdAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), rev: shaC2, author: "dev"},
		{from: "testing", to: "testing", action: domain.CardTransitionActionAccept, createdAt: base.Add(5 * time.Minute).Format(time.RFC3339Nano), rev: shaC2, author: domain.Coordinator, reason: "Принята после проверки"},
		{from: "testing", to: "done", action: domain.CardTransitionActionCloseDone, createdAt: completed.Format(time.RFC3339Nano), rev: shaC2, author: domain.Coordinator, reason: "Закрыто"},
	})
	return reqID
}

func checkReviewFlowAcceptanceParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	if cliReq.Quality.CompletedCards != 3 || cliReq.Quality.ReviewSubmissions != 6 ||
		cliReq.Quality.ReviewReturns != 2 || cliReq.Quality.ReworkReturns != 3 ||
		cliReq.Quality.FirstPassAcceptedCards != 1 {
		t.Fatalf("unexpected CLI review_flow quality: %+v", cliReq.Quality)
	}
	acc := client.FetchRequestAcceptance(t.Context(), reqID, "Проект координатора", "Приёмка review_flow_v1 с двумя возвратами")
	if acc.MetricsError != "" || acc.ReviewsError != "" || acc.TransitionsError != "" {
		t.Fatalf("unexpected acceptance fetch errors: %+v", acc)
	}
	// Card C's testing rework must appear as OtherPostReview=1 with Reopens=0!
	var sawTestingOther bool
	for _, info := range acc.CardReopens {
		if info.Reopens != 0 {
			t.Fatalf("review_flow must report 0 reopens from done, got %+v", info)
		}
		if info.OtherPostReview == 1 {
			sawTestingOther = true
		}
	}
	if !sawTestingOther {
		t.Fatalf("expected Card C OtherPostReview=1 in acceptance CardReopens: %+v", acc.CardReopens)
	}

	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &acc})
	lines := tui.RenderPlainLines(s, 140, 80, base.Add(15*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
	for _, want := range []string{
		"Приняты с 1-го раза: 1/3 (33.3%) · готово карточек: 3",
		"Отправок на ревью: 6 · возвратов с ревью: 2 · всего возвратов в разработку: 3 · ср. итераций ревью: 2.00",
		"Переоткрытия (из «готова»): 0 · возвратов после ревью из др. стадий: 1",
		"Карточка А (2 возврата) [готова]: возвратов с ревью 2 · переоткрытий 0 · всего возвратов в разработку 2 · отправок на ревью 3",
		"Карточка В (возврат с проверки) [готова]: возвратов с ревью 0 · переоткрытий 0 (из др. стадий: 1) · всего возвратов в разработку 1 · отправок на ревью 2",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("review_flow acceptance CLI<->TUI parity missing %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

type rfParityChronologySeed struct {
	reqID    string
	cardA    string
	cardB    string
	shaA2    string
	shaB1    string
	tAcceptA string
}

func seedReviewFlowPreClosePassedRevmux(t *testing.T, db *sql.DB, projID string, base time.Time) rfParityChronologySeed {
	t.Helper()
	started := base.Add(10 * time.Second)
	reqID := seedRequestRecord(t, db, projID, "Приёмка review_flow_v1 до и после закрытия", "in_progress", true, &base, &started, nil)
	if _, err := db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?`, domain.RequestProtocolReviewFlow, reqID); err != nil {
		t.Fatal(err)
	}
	shaA1, shaA2, shaB1 := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	cCreated := base.Add(15 * time.Second)
	tAcceptA := base.Add(5 * time.Minute).Format(time.RFC3339Nano)
	tAcceptB := base.Add(6 * time.Minute).Format(time.RFC3339Nano)

	cardA := seedCardWithSteps(t, db, reqID, "RF Карта А (testing rework)", "testing", nil, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(20 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano), rev: shaA1, author: "dev"},
		{from: "review", to: "testing", action: domain.CardTransitionActionStageAdvance, createdAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), rev: shaA1, author: domain.Coordinator, reason: "На проверку"},
		{from: "testing", to: "testing", action: domain.CardTransitionActionRework, createdAt: base.Add(3 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Поправить тест"},
		{from: "testing", to: "testing", action: domain.CardTransitionActionResubmit, createdAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), rev: shaA2, author: "dev"},
		{from: "testing", to: "testing", action: domain.CardTransitionActionAccept, createdAt: tAcceptA, rev: shaA2, author: domain.Coordinator, reason: "Принята А"},
	})
	setParityCardAcceptance(t, db, cardA, 7, shaA2, &domain.CardAcceptance{
		Version: 7, Revision: shaA2, Author: domain.Coordinator, Reason: "Принята А", AcceptedAt: tAcceptA,
	})

	cardB := seedCardWithSteps(t, db, reqID, "RF Карта Б (зависимая)", "review", []string{cardA}, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(5*time.Minute + 10*time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(5*time.Minute + 30*time.Second).Format(time.RFC3339Nano), rev: shaB1, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: tAcceptB, rev: shaB1, author: domain.Coordinator, reason: "Принята Б"},
	})
	setParityCardAcceptance(t, db, cardB, 4, shaB1, &domain.CardAcceptance{
		Version: 4, Revision: shaB1, Author: domain.Coordinator, Reason: "Принята Б", AcceptedAt: tAcceptB,
		Dependencies: []domain.CardDependencyAcceptance{{CardID: cardA, Version: 7, Revision: shaA2}},
	})

	revDur, revTok := int64(4200), int64(11000)
	seedReviewRound(t, db, reqID, 1, "hybrid-final", domain.RequestReviewPassed, 0,
		base.Add(7*time.Minute), base.Add(7*time.Minute+5*time.Second), &revDur, &revTok)
	return rfParityChronologySeed{reqID: reqID, cardA: cardA, cardB: cardB, shaA2: shaA2, shaB1: shaB1, tAcceptA: tAcceptA}
}

func setParityCardAcceptance(t *testing.T, db *sql.DB, cardID string, ver int64, rev string, acc *domain.CardAcceptance) {
	t.Helper()
	accJSON, err := json.Marshal(acc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`UPDATE request_cards SET record=json_set(record,'$.review_status',?,'$.revision',?,'$.version',?,'$.acceptance',json(?)) WHERE id=?`,
		domain.CardReviewStatusAccepted, rev, ver, string(accJSON), cardID); err != nil {
		t.Fatal(err)
	}
}

func closeReviewFlowParityRequest(t *testing.T, db *sql.DB, seed rfParityChronologySeed, closeAt time.Time) {
	t.Helper()
	tClose := closeAt.UTC().Format(time.RFC3339Nano)
	resJSON, err := json.Marshal(&domain.RequestResult{
		Cards:        []domain.VerifiedCard{{CardID: seed.cardA, Version: 7, Revision: seed.shaA2}, {CardID: seed.cardB, Version: 4, Revision: seed.shaB1}},
		Revision:     seed.shaB1,
		Verification: "all checks green",
		Summary:      "Closed cleanly",
		Author:       domain.Coordinator,
		CreatedAt:    tClose,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(),
		`UPDATE work_requests SET record=json_set(record,'$.state','done','$.result',json(?)) WHERE id=?`,
		string(resJSON), seed.reqID); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		id, from, rev string
		ver           int64
	}{
		{seed.cardA, "testing", seed.shaA2, 8},
		{seed.cardB, "review", seed.shaB1, 5},
	} {
		if _, err := db.ExecContext(t.Context(),
			`UPDATE request_cards SET record=json_set(record,'$.state','done','$.version',?) WHERE id=?`,
			item.ver, item.id); err != nil {
			t.Fatal(err)
		}
		trJSON, err := json.Marshal(domain.CardTransition{
			RequestID: seed.reqID, CardID: item.id, From: item.from, To: "done",
			Action: domain.CardTransitionActionCloseDone, Revision: item.rev, Version: item.ver,
			Author: domain.Coordinator, Reason: "Closed cleanly", CreatedAt: tClose,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(),
			`INSERT INTO request_transitions(request_id,card_id,record) VALUES(?,?,?)`,
			seed.reqID, item.id, string(trJSON)); err != nil {
			t.Fatal(err)
		}
	}
}

func checkReviewFlowPostRoundReworkParity(t *testing.T, db *sql.DB, baseURL string, client *tui.Client, projID string, base time.Time) {
	t.Helper()
	started := base.Add(10 * time.Second)
	cCreated := base.Add(15 * time.Second)
	shaA1 := strings.Repeat("a", 40)
	reworkReqID := seedRequestRecord(t, db, projID, "Приёмка review_flow_v1 с доработкой после раунда", "in_progress", true, &base, &started, nil)
	if _, err := db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?`, domain.RequestProtocolReviewFlow, reworkReqID); err != nil {
		t.Fatal(err)
	}
	reworkCard := seedCardWithSteps(t, db, reworkReqID, "Карта с доработкой после revmux", "review", nil, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(20 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano), rev: shaA1, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(5 * time.Minute).Format(time.RFC3339Nano), rev: shaA1, author: domain.Coordinator, reason: "Принята"},
		{from: "review", to: "review", action: domain.CardTransitionActionRework, createdAt: base.Add(8 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Исправление после раунда"},
	})
	if _, err := db.ExecContext(t.Context(),
		`UPDATE request_cards SET record=json_set(record,'$.review_status',?,'$.revision',?,'$.version',5) WHERE id=?`,
		domain.CardReviewStatusReworkRequested, shaA1, reworkCard); err != nil {
		t.Fatal(err)
	}
	revDur, revTok := int64(4200), int64(11000)
	seedReviewRound(t, db, reworkReqID, 1, "hybrid-final", domain.RequestReviewPassed, 0,
		base.Add(7*time.Minute), base.Add(7*time.Minute+5*time.Second), &revDur, &revTok)

	rewAcc := client.FetchRequestAcceptance(t.Context(), reworkReqID, "Проект ревью", "Приёмка review_flow_v1 с доработкой после раунда")
	sRew := tui.NewState(baseURL)
	sRew.Views = append(sRew.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &rewAcc})
	rewFlat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(sRew, 140, 80, base.Add(10*time.Minute)), "\n")), " ")
	if !strings.Contains(rewFlat, "раунд устарел") {
		t.Fatalf("post-round rework in review_flow_v1 must still mark passed round outdated:\n%s", rewFlat)
	}
}

func checkReviewFlowPassedRevmuxChronologyParity(t *testing.T, db *sql.DB, baseURL string, client *tui.Client, projID string, base time.Time) {
	t.Helper()
	seed := seedReviewFlowPreClosePassedRevmux(t, db, projID, base)

	// 1. BEFORE close: all cards validly accepted (none done yet) -> MUST NOT show "раунд устарел".
	preAcc := client.FetchRequestAcceptance(t.Context(), seed.reqID, "Проект ревью", "Приёмка review_flow_v1 до и после закрытия")
	if preAcc.MetricsError != "" || preAcc.ReviewsError != "" || preAcc.RequestError != "" || preAcc.CardsError != "" || preAcc.TransitionsError != "" {
		t.Fatalf("unexpected pre-close acceptance errors: %+v", preAcc)
	}
	sPre := tui.NewState(baseURL)
	sPre.Views = append(sPre.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &preAcc})
	preFlat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(sPre, 140, 80, base.Add(8*time.Minute)), "\n")), " ")
	if !strings.Contains(preFlat, "последний записанный раунд 1 из 1 (профиль hybrid-final): пройдено (блок. замечаний: 0); запрос не завершён — применимость к текущим версиям карточек и ревизии не подтверждена до закрытия") {
		t.Fatalf("pre-close review_flow_v1 missing expected pre-closure qualification:\n%s", preFlat)
	}
	if strings.Contains(preFlat, "раунд устарел") || strings.Contains(preFlat, "есть незавершённые карточки") {
		t.Fatalf("pre-close accepted review_flow_v1 must not render outdated warning:\n%s", preFlat)
	}

	// 2. AFTER atomic close: close_done transitions and Result.CreatedAt are later than revmux round ->
	//    MUST show confirmed passed revmux, NOT "раунд устарел"!
	closeReviewFlowParityRequest(t, db, seed, base.Add(9*time.Minute))
	postAcc := client.FetchRequestAcceptanceWithOptions(t.Context(), seed.reqID, "Проект ревью", "Приёмка review_flow_v1 до и после закрытия", tui.FetchRequestAcceptanceOptions{
		Force: true, IncludeMetrics: true, IncludeReviews: true, IncludeHistory: true,
	})
	if postAcc.MetricsError != "" || postAcc.ReviewsError != "" || postAcc.RequestError != "" || postAcc.CardsError != "" || postAcc.TransitionsError != "" {
		t.Fatalf("unexpected post-close acceptance errors: %+v", postAcc)
	}
	if got := postAcc.CardReopens[seed.cardA].LatestTransitionAt; got != seed.tAcceptA {
		t.Fatalf("post-close CardReopens[%s].LatestTransitionAt=%q, want %q (excluding close_done)", seed.cardA, got, seed.tAcceptA)
	}
	sPost := tui.NewState(baseURL)
	sPost.Views = append(sPost.Views, tui.ViewFrame{Kind: tui.ViewRequestAcceptance, Acceptance: &postAcc})
	postFlat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(sPost, 140, 80, base.Add(10*time.Minute)), "\n")), " ")
	if !strings.Contains(postFlat, "Итоговый revmux: пройден (раунд 1 из 1, профиль hybrid-final, блок. замечаний: 0)") {
		t.Fatalf("post-close review_flow_v1 must confirm passed revmux:\n%s", postFlat)
	}
	if strings.Contains(postFlat, "раунд устарел") || strings.Contains(postFlat, "есть незавершённые карточки") || strings.Contains(postFlat, "не подтверждена") {
		t.Fatalf("post-close review_flow_v1 must not render outdated or unconfirmed warning:\n%s", postFlat)
	}

	// 3. Genuine post-round rework on a review_flow_v1 request MUST still be flagged as outdated!
	checkReviewFlowPostRoundReworkParity(t, db, baseURL, client, projID, base)
}
