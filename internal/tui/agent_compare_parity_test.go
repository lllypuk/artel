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

type richTurnSeed struct {
	participant, role string
	cardID            *string
	phase             string // "setup" | "running"
	claimed           time.Time
	promptStarted     *time.Time
	ended             *time.Time
	reconciled        *time.Time
	outcome           string
	failureKind       string
	blocked           int
	unblocked         *time.Time
	recoveryMode      string
	adapter           string
	profileKey        string
	model             string
	levelID           string
	levelValue        string
	modelCalls        *int64
	inputTokens       *int64
	outputTokens      *int64
	cachedRead        *int64
	cachedWrite       *int64
	thoughtTokens     *int64
	totalTokens       *int64
	costAmount        *float64
	costCurrency      string
}

func nullableStringArg(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableTimeArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func nullableInt64Arg(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullableFloat64Arg(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func seedRichTurn(t *testing.T, db *sql.DB, projID, reqID string, s richTurnSeed) {
	t.Helper()
	var cardVal any
	if s.cardID != nil {
		cardVal = *s.cardID
	}
	var durMS, setupMS, promptMS any
	if s.ended != nil {
		durMS = s.ended.Sub(s.claimed).Milliseconds()
		if s.promptStarted != nil {
			setupMS = s.promptStarted.Sub(s.claimed).Milliseconds()
			promptMS = s.ended.Sub(*s.promptStarted).Milliseconds()
		} else if s.phase == "setup" {
			setupMS = s.ended.Sub(s.claimed).Milliseconds()
		}
	}
	_, err := db.ExecContext(t.Context(), `INSERT INTO acp_turns(
 claim_id,project_id,request_id,participant,role,card_id,status,phase,
 claimed_at,prompt_started_at,ended_at,reconciled_at,duration_ms,setup_ms,prompt_ms,
 outcome,failure_kind,blocked,unblocked_at,recovery_mode,
 adapter,profile_key,configured_model,configured_level_id,configured_level_value,
 usage_model_calls,usage_input_tokens,usage_output_tokens,usage_cached_read_tokens,
 usage_cached_write_tokens,usage_thought_tokens,usage_total_tokens,usage_cost_amount,usage_cost_currency
) VALUES(?,?,?,?,?,?,'closed',?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewV4().String(), projID, reqID, s.participant, s.role, cardVal, s.phase,
		s.claimed.UTC().Format(time.RFC3339Nano), nullableTimeArg(s.promptStarted),
		nullableTimeArg(s.ended), nullableTimeArg(s.reconciled), durMS, setupMS, promptMS,
		nullableStringArg(s.outcome), nullableStringArg(s.failureKind),
		s.blocked, nullableTimeArg(s.unblocked), nullableStringArg(s.recoveryMode),
		nullableStringArg(s.adapter), nullableStringArg(s.profileKey), nullableStringArg(s.model),
		nullableStringArg(s.levelID), nullableStringArg(s.levelValue),
		nullableInt64Arg(s.modelCalls), nullableInt64Arg(s.inputTokens), nullableInt64Arg(s.outputTokens),
		nullableInt64Arg(s.cachedRead), nullableInt64Arg(s.cachedWrite), nullableInt64Arg(s.thoughtTokens),
		nullableInt64Arg(s.totalTokens), nullableFloat64Arg(s.costAmount), nullableStringArg(s.costCurrency),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func i64p(v int64) *int64       { return &v }
func f64p(v float64) *float64   { return &v }
func tp(t time.Time) *time.Time { return &t }

// TestAgentCompareRealSQLiteAndCLIParity verifies end-to-end numerical and
// semantic parity between real SQLite-backed GET /v1/stats/agents?request_id=,
// GET /v1/stats/requests/{id}, and GET /v1/stats/requests/{id}/reviews (the
// exact endpoints backing artelctl stats agents --request, stats request, and
// stats reviews) and the rendered "Сравнение агентов" screen in arteltui.
//
// Observable failure protected:
//   - Unknown durations or missing token metrics rendered as 0 or 0%, or
//     unqualified shares computed as if missing turns were zero.
//   - ACP turns substituted for model_calls, fabricated cost, revmux mixed into
//     ACP agent shares, or request-level owner messages misattributed to a
//     profile slice.
//
// Coverage gap:
//   - Existing report_parity_test.go and card_compare_parity_test.go do not
//     query /v1/stats/agents or verify agent role/profile/model shares.
func TestAgentCompareRealSQLiteAndCLIParity(t *testing.T) {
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

	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	projID := seedProject(t, db, "Проект агентов", filepath.Join(dir, "repo-agents"), domain.ReviewModeRevmux, base)

	fullReqID := seedMultiAgentRichRequest(t, db, projID, base)
	partialReqID := seedIncompleteAgentRequest(t, db, projID, base)
	emptyReqID := seedRequestRecord(t, db, projID, "Пустой запрос без ходов", "todo", false, &base, nil, nil)
	zeroTokReqID := seedTrueZeroTokenAgentRequest(t, db, projID, base)

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = api.Protect(parityOwnerToken, srv.Listener.Addr().String(), api.New(t.Context(), st))
	localtest.Start(t, srv)
	defer srv.Close()

	client, err := tui.NewClient(localtest.Daemon(t, srv.URL), parityOwnerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	t.Run("multi_role_profiles_models_retries_recoveries_and_revmux", func(t *testing.T) {
		checkMultiAgentRichParity(t, srv.URL, client, fullReqID, base)
	})
	t.Run("incomplete_unknown_no_model_calls_no_cost_no_false_zeros", func(t *testing.T) {
		checkIncompleteAgentParity(t, srv.URL, client, partialReqID, base)
	})
	t.Run("empty_request_zero_turns", func(t *testing.T) {
		checkEmptyAgentParity(t, srv.URL, client, emptyReqID, base)
	})
	t.Run("true_zero_reported_tokens_distinct_from_missing", func(t *testing.T) {
		checkTrueZeroTokenAgentParity(t, srv.URL, client, zeroTokReqID, base)
	})
}

func seedMultiAgentRichRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(15 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Сравнение агентов по ролям и профилям", "done", true, &base, &started, &completed)

	fmtTS := func(d time.Duration) string { return base.Add(d).UTC().Format(time.RFC3339Nano) }
	card1 := seedCardAndTransitions(t, db, reqID, "Ядро", "done", base.Add(20*time.Second), [][3]string{
		{"planned", "development", fmtTS(30 * time.Second)},
		{"development", "review", fmtTS(5 * time.Minute)},
		{"review", "done", fmtTS(6 * time.Minute)},
	})
	card2 := seedCardAndTransitions(t, db, reqID, "Интерфейс", "done", base.Add(20*time.Second), [][3]string{
		{"planned", "development", fmtTS(6 * time.Minute)},
		{"development", "review", fmtTS(9 * time.Minute)},
		{"review", "done", fmtTS(10 * time.Minute)},
	})

	// 1. Coordinator turn (codex / coord-codex / gpt-5.4 / reasoning_effort=high):
	//    20s total = 2s setup + 18s prompt; 3 model calls; 2000 total tokens; USD 0.12.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: domain.Coordinator, role: domain.Coordinator,
		phase: "running", claimed: base.Add(10 * time.Second),
		promptStarted: tp(base.Add(12 * time.Second)), ended: tp(base.Add(30 * time.Second)),
		outcome: "completed", adapter: "codex", profileKey: "coord-codex",
		model: "gpt-5.4", levelID: "reasoning_effort", levelValue: "high",
		modelCalls: i64p(3), inputTokens: i64p(1200), outputTokens: i64p(400),
		cachedRead: i64p(300), cachedWrite: i64p(100), thoughtTokens: i64p(50),
		totalTokens: i64p(2000), costAmount: f64p(0.12), costCurrency: "USD",
	})

	// 2. Developer card1 (agy / dev-agy / gemini-pro):
	//    2a. Setup-only failed_start (5s) with automatic_setup_retry; 0 tokens reported.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "setup", claimed: base.Add(35 * time.Second), ended: tp(base.Add(40 * time.Second)),
		outcome: "failed_start", failureKind: "spawn",
		recoveryMode: store.ACPRecoveryModeSetupRetry,
		adapter:      "agy", profileKey: "dev-agy", model: "gemini-pro",
		modelCalls: i64p(0), inputTokens: i64p(0), outputTokens: i64p(0),
		cachedRead: i64p(0), cachedWrite: i64p(0), thoughtTokens: i64p(0),
		totalTokens: i64p(0), costAmount: f64p(0), costCurrency: "USD",
	})
	//    2b. Follow-up after setup retry, hits timeout & gets blocked (25s: 5s setup + 20s prompt),
	//        then unblocked by owner -> confirmed_owner_unblocks=1.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "running", claimed: base.Add(45 * time.Second),
		promptStarted: tp(base.Add(50 * time.Second)), ended: tp(base.Add(70 * time.Second)),
		outcome: "timeout", failureKind: "timeout",
		blocked: 1, unblocked: tp(base.Add(90 * time.Second)), recoveryMode: store.ACPRecoveryModeOwnerUnblock,
		adapter: "agy", profileKey: "dev-agy", model: "gemini-pro",
		modelCalls: i64p(2), inputTokens: i64p(1500), outputTokens: i64p(500),
		cachedRead: i64p(400), cachedWrite: i64p(100), thoughtTokens: i64p(0),
		totalTokens: i64p(2500), costAmount: f64p(0.25), costCurrency: "USD",
	})
	//    2c. Follow-up after owner unblock (30s: 3s setup + 27s prompt), completes cleanly.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "running", claimed: base.Add(100 * time.Second),
		promptStarted: tp(base.Add(103 * time.Second)), ended: tp(base.Add(130 * time.Second)),
		outcome: "completed", adapter: "agy", profileKey: "dev-agy", model: "gemini-pro",
		modelCalls: i64p(4), inputTokens: i64p(2000), outputTokens: i64p(1000),
		cachedRead: i64p(500), cachedWrite: i64p(0), thoughtTokens: i64p(100),
		totalTokens: i64p(3500), costAmount: f64p(0.35), costCurrency: "USD",
	})

	// 3. Developer card2 (pi / dev-pi / claude-sonnet) overlapping card1's [100s..130s] turn
	//    so total summed ACP duration stays 100s while de-overlapped wall-clock is 85s (dev 65s):
	//    3a. Setup-only daemon restart -> automatic_setup_requeues=1 (5s: [105s..110s]).
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card2, role: "developer", cardID: &card2,
		phase: "setup", claimed: base.Add(105 * time.Second), ended: tp(base.Add(110 * time.Second)),
		outcome: "interrupted", failureKind: "daemon_restart",
		recoveryMode: store.ACPRecoveryModeRestartRequeue,
		adapter:      "pi", profileKey: "dev-pi", model: "claude-sonnet",
		modelCalls: i64p(0), inputTokens: i64p(0), outputTokens: i64p(0),
		cachedRead: i64p(0), cachedWrite: i64p(0), thoughtTokens: i64p(0),
		totalTokens: i64p(0), costAmount: f64p(0), costCurrency: "USD",
	})
	//    3b. Follow-up after auto requeue (15s: 2s setup + 13s prompt, [120s..135s]), completes cleanly.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card2, role: "developer", cardID: &card2,
		phase: "running", claimed: base.Add(120 * time.Second),
		promptStarted: tp(base.Add(122 * time.Second)),
		ended:         tp(base.Add(135 * time.Second)),
		outcome:       "completed", adapter: "pi", profileKey: "dev-pi", model: "claude-sonnet",
		modelCalls: i64p(2), inputTokens: i64p(1000), outputTokens: i64p(500),
		cachedRead: i64p(400), cachedWrite: i64p(100), thoughtTokens: i64p(0),
		totalTokens: i64p(2000), costAmount: f64p(0.18), costCurrency: "USD",
	})

	// Request-level owner decision & owner channel recovery (released_block=1).
	decRec, err := json.Marshal(domain.RequestDecision{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.Coordinator,
		Question: "Проверить?", Scope: "TUI", Options: []string{"Да", "Нет"}, Recommendation: "Да",
		Choice: "Да", CreatedAt: fmtTS(70 * time.Second), AnsweredAt: fmtTS(85 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_decisions(id,request_id,record) VALUES(?,?,?)`,
		uuid.NewV4().String(), reqID, string(decRec)); err != nil {
		t.Fatal(err)
	}
	msgRec, err := json.Marshal(domain.ChannelMessage{
		ID: uuid.NewV4().String(), RequestID: reqID, Author: domain.RequestOwner,
		Recipient: card1, Text: "Продолжай", CreatedAt: fmtTS(90 * time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO request_channel(id,request_id,record,released_block) VALUES(?,?,?,1)`,
		uuid.NewV4().String(), reqID, string(msgRec)); err != nil {
		t.Fatal(err)
	}

	// Separate revmux round (must stay strictly outside ACP agent totals and shares).
	revDur, revTok := int64(7500), int64(44000)
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewPassed, 0,
		base.Add(11*time.Minute), base.Add(11*time.Minute+8*time.Second), &revDur, &revTok)
	return reqID
}

func checkMultiAgentRichParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	var cliAgents store.AgentMetricsReport
	var cliReq store.RequestMetricsReport
	var cliRev store.RequestReviewsMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/agents?request_id="+reqID, &cliAgents)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID+"/reviews", &cliRev)

	// Sanity-check real SQLite output:
	// Total ACP time = 20s (coord) + 60s (dev-agy) + 20s (dev-pi) = 100s -> coord 20.0%, dev 80.0% (60.0% + 20.0%).
	// De-overlapped wall-clock is strictly smaller: 85s total (dev 65s) because dev-pi overlaps dev-agy [100s..130s].
	// Total ACP tokens = 2000 (coord) + 6000 (dev-agy) + 2000 (dev-pi) = 10000 -> coord 20.0%, dev 80.0% (60.0% + 20.0%).
	if cliAgents.Totals.Effort.TotalMS == nil || *cliAgents.Totals.Effort.TotalMS != 100_000 {
		t.Fatalf("expected total ACP duration 100000ms from SQLite, got %+v", cliAgents.Totals.Effort)
	}
	if cliAgents.Totals.Effort.WallClockActiveMS == nil || *cliAgents.Totals.Effort.WallClockActiveMS != 85_000 {
		t.Fatalf("expected de-overlapped ACP wall-clock 85000ms (< 100000ms sum), got %+v", cliAgents.Totals.Effort)
	}
	if cliReq.Effort.Developer.WallClockActiveMS == nil || *cliReq.Effort.Developer.WallClockActiveMS != 65_000 {
		t.Fatalf("expected de-overlapped developer wall-clock 65000ms (< 80000ms sum), got %+v", cliReq.Effort.Developer)
	}
	if cliAgents.Totals.Usage.TotalTokens.Total == nil || *cliAgents.Totals.Usage.TotalTokens.Total != 10_000 {
		t.Fatalf("expected total ACP tokens 10000 from SQLite, got %+v", cliAgents.Totals.Usage.TotalTokens)
	}
	if cliAgents.Totals.Reliability.PromptedTurns != 4 || cliAgents.Totals.Reliability.SetupOnlyAttempts != 2 {
		t.Fatalf("expected 4 prompted + 2 setup-only turns, got %+v", cliAgents.Totals.Reliability)
	}
	if len(cliAgents.Groups) != 3 {
		t.Fatalf("expected 3 agent slices, got %d", len(cliAgents.Groups))
	}

	ac := client.FetchAgentCompare(t.Context(), reqID, "Проект агентов", "Сравнение агентов по ролям и профилям")
	if ac.AgentsError != "" || ac.MetricsError != "" || ac.ReviewsError != "" {
		t.Fatalf("unexpected fetch errors: agents=%q metrics=%q reviews=%q", ac.AgentsError, ac.MetricsError, ac.ReviewsError)
	}

	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(20 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewAgentCompare, AgentCompare: &ac})

	lines := tui.RenderPlainLines(s, 140, 80, base.Add(20*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")

	for _, want := range []string{
		"СРАВНЕНИЕ АГЕНТОВ",
		fmt.Sprintf("Прошедшее время запроса: %s (завершён)", tui.FormatReportDurationMS(cliReq.Flow.LeadTimeMS)),
		fmt.Sprintf("Работа агентов ACP (без перекрытий): %s", tui.FormatReportDurationMS(cliAgents.Totals.Effort.WallClockActiveMS)),
		fmt.Sprintf("Сумма ходов ACP (база долей): %s", tui.FormatReportDurationMS(cliAgents.Totals.Effort.TotalMS)),
		fmt.Sprintf("Фазы ACP: работа с заданием %s · подготовка %s · Ходы ACP: 6 (с заданием: 4, только подгот.: 2) · Запросы к модели: 11 (6/6 ход.)",
			tui.FormatReportDurationMS(cliAgents.Totals.Effort.PromptMS),
			tui.FormatReportDurationMS(cliAgents.Totals.Effort.SetupMS)),
		"Токены ACP: всего 10000 (6/6 ход.) · вход 5700 · выход 2400 · кеш-чт. 1600 · кеш-зап. 300 · рассужд. 150",
		"Стоимость ACP: USD 0.9 (6/6 ход.)",
		"Внешнее ревью revmux (отдельно от ACP, в доли агентов не входит): раундов 1 · длит. revmux 7.5с (демон: 8с) · токены revmux 44000 (1/1 раунд.)",
		"Полнота и основание долей: время: полн. (6/6 ход.) · токены: полн. (6/6 ход.)",
		"автоповт. подгот. 1 · автоперепост. 1 · восст. владельцем (разблок. ходов) 1 · повт. после сбоя 3 (после автоповт.: 1, после перепост.: 1, после разблок.: 1)",
		"На уровне запроса (не относится к одному профилю): снятий блокировки в канале 1 · решений владельца 1 (ответов 1, откр. 0) · сообщений владельца 1",
		"Координатор — время: 20.0% (20с) · токены: 20.0% (2000 (1/1 ход.))",
		"Разработчики — время: 80.0% (1м 20с, без перекр. 1м 05с) · токены: 80.0% (8000 (5/5 ход.))",
		"[Координатор] адаптер: codex · профиль: coord-codex · модель: gpt-5.4 · уровень: reasoning_effort=high",
		"[Разработчик] адаптер: agy · профиль: dev-agy · модель: gemini-pro",
		"Доли: время 60.0% (1м 00с) · токены 60.0% (6000 (3/3 ход.))",
		"[Разработчик] адаптер: pi · профиль: dev-pi · модель: claude-sonnet",
		"Доли: время 20.0% (20с) · токены 20.0% (2000 (2/2 ход.))",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("rendered agent compare missing CLI-parity fragment %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	// Ensure revmux tokens (44000) were never added to ACP tokens (10000 -> 54000).
	if strings.Contains(flat, "54000") {
		t.Fatalf("revmux tokens must never be mixed into ACP total tokens:\n%s", strings.Join(lines, "\n"))
	}
}

func seedIncompleteAgentRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(1 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Неполные метрики агентов", "in_progress", false, &base, &started, nil)
	card1 := seedCardAndTransitions(t, db, reqID, "Незавершённая", "development", base.Add(1*time.Minute), [][3]string{
		{"planned", "development", base.Add(70 * time.Second).UTC().Format(time.RFC3339Nano)},
	})

	// Coordinator turn: known duration (30s) and known tokens (1500), but NO model_calls and NO cost.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: domain.Coordinator, role: domain.Coordinator,
		phase: "running", claimed: base.Add(1 * time.Minute),
		promptStarted: tp(base.Add(65 * time.Second)), ended: tp(base.Add(90 * time.Second)),
		outcome: "completed", adapter: "codex", profileKey: "coord-main", model: "gpt-5.4",
		inputTokens: i64p(1000), outputTokens: i64p(500), totalTokens: i64p(1500),
	})

	// Developer reconciled turn: ended_at=NULL (unknown duration), reconciled_at set, all usage NULL, adapter/model NULL.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "running", claimed: base.Add(2 * time.Minute),
		reconciled: tp(base.Add(4 * time.Minute)),
		outcome:    "interrupted", failureKind: "daemon_restart",
	})
	return reqID
}

func checkIncompleteAgentParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	var cliAgents store.AgentMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/agents?request_id="+reqID, &cliAgents)
	if cliAgents.Totals.Effort.UnknownDurationTurns != 1 || cliAgents.Totals.Usage.TotalTokens.MissingTurns != 1 {
		t.Fatalf("expected 1 unknown duration turn and 1 missing token turn, got effort=%+v usage=%+v",
			cliAgents.Totals.Effort, cliAgents.Totals.Usage.TotalTokens)
	}
	if cliAgents.Totals.Usage.ModelCalls.Total != nil {
		t.Fatalf("expected nil model_calls in SQLite fixture, got %+v", cliAgents.Totals.Usage.ModelCalls)
	}

	ac := client.FetchAgentCompare(t.Context(), reqID, "Проект агентов", "Неполные метрики агентов")
	if ac.AgentsError != "" || ac.MetricsError != "" || ac.ReviewsError != "" {
		t.Fatalf("unexpected errors: agents=%q metrics=%q reviews=%q", ac.AgentsError, ac.MetricsError, ac.ReviewsError)
	}

	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(10 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewAgentCompare, AgentCompare: &ac})

	lines := tui.RenderPlainLines(s, 140, 80, base.Add(10*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")

	for _, want := range []string{
		"Фазы ACP: работа с заданием 25с (неполн.: 1/2 ход.) · подготовка 5с (неполн.: 1/2 ход.)",
		"Запросы к модели: н/д (0/2 ход.; не равно числу ходов ACP)",
		"Стоимость ACP: н/д (0/2 ход.; адаптер не сообщил, из токенов не выводится)",
		"Полнота и основание долей: время: неполн. (1/2 ход., неизв.: 1) — доли только по известным ходам, неизв. ≠ 0 · токены: неполн. (1/2 ход., без данных: 1) — доли только от учтённых ходов, неизв. ≠ 0",
		"Координатор — время: 100.0% по изв. (неполн.: база 1/2 ход.) (30с) · токены: 100.0% от учт. (неполн.: база 1/2 ход.) (1500 (1/1 ход.))",
		"Разработчики — время: н/д (неизв. длит.: 1 ход.) (н/д (неизв.: 1/1 ход.)) · токены: н/д (нет данных: 0/1 ход.) (н/д (0/1 ход.))",
		"Ходы: 1 (с заданием: 1, только подгот.: 0) · задание н/д (неизв.: 1/1 ход.)",
		"[Разработчик] адаптер: неизв. · профиль: неизв. · модель: неизв.",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("incomplete agent compare missing fragment %q\nfull output:\n%s", want, strings.Join(lines, "\n"))
		}
	}
	for _, forbid := range []string{
		"Разработчики — время: 0.0%",
		"Разработчики — время: 0с",
		"задание 0с (0 ход.)",
		"токены: 0.0%",
		"Запросы к модели: 2",
		"USD",
	} {
		if strings.Contains(flat, forbid) {
			t.Errorf("incomplete agent compare must not contain false zero/fabricated value %q\nfull output:\n%s", forbid, strings.Join(lines, "\n"))
		}
	}
}

func checkEmptyAgentParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	ac := client.FetchAgentCompare(t.Context(), reqID, "Проект агентов", "Пустой запрос без ходов")
	if ac.AgentsError != "" || ac.MetricsError != "" || ac.ReviewsError != "" {
		t.Fatalf("unexpected errors: agents=%q metrics=%q reviews=%q", ac.AgentsError, ac.MetricsError, ac.ReviewsError)
	}
	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(2 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewAgentCompare, AgentCompare: &ac})

	lines := tui.RenderPlainLines(s, 120, 40, base.Add(2*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
	for _, want := range []string{
		"Ходы ACP: 0 (с заданием: 0, только подгот.: 0)",
		"Полнота и основание долей: время: нет ходов ACP · токены: нет ходов ACP",
		"Активности агентов ACP по запросу пока нет.",
		"Срезов агентов по профилям и моделям пока нет.",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("empty agent compare missing %q\n%s", want, strings.Join(lines, "\n"))
		}
	}
}

func seedTrueZeroTokenAgentRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(2 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Истинный ноль токенов", "done", false, &base, &started, &completed)
	card1 := seedCardAndTransitions(t, db, reqID, "Карточка 0", "done", base.Add(15*time.Second), [][3]string{
		{"planned", "done", base.Add(90 * time.Second).UTC().Format(time.RFC3339Nano)},
	})
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: domain.Coordinator, role: domain.Coordinator,
		phase: "running", claimed: base.Add(10 * time.Second),
		promptStarted: tp(base.Add(15 * time.Second)), ended: tp(base.Add(40 * time.Second)),
		outcome: "completed", adapter: "codex", profileKey: "coord", model: "gpt-5.4",
		modelCalls: i64p(1), inputTokens: i64p(800), outputTokens: i64p(200), totalTokens: i64p(1000),
	})
	// Developer reported explicit 0 tokens (reported_turns=1, missing_turns=0) and 10s duration.
	seedRichTurn(t, db, projID, reqID, richTurnSeed{
		participant: card1, role: "developer", cardID: &card1,
		phase: "setup", claimed: base.Add(50 * time.Second), ended: tp(base.Add(60 * time.Second)),
		outcome: "completed", adapter: "pi", profileKey: "dev", model: "sonnet",
		modelCalls: i64p(0), inputTokens: i64p(0), outputTokens: i64p(0), totalTokens: i64p(0),
	})
	return reqID
}

func checkTrueZeroTokenAgentParity(t *testing.T, baseURL string, client *tui.Client, reqID string, base time.Time) {
	t.Helper()
	ac := client.FetchAgentCompare(t.Context(), reqID, "Проект агентов", "Истинный ноль токенов")
	if ac.AgentsError != "" || ac.MetricsError != "" || ac.ReviewsError != "" {
		t.Fatalf("unexpected errors: agents=%q metrics=%q reviews=%q", ac.AgentsError, ac.MetricsError, ac.ReviewsError)
	}
	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(5 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewAgentCompare, AgentCompare: &ac})

	lines := tui.RenderPlainLines(s, 140, 60, base.Add(5*time.Minute))
	flat := strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
	for _, want := range []string{
		"Полнота и основание долей: время: полн. (2/2 ход.) · токены: полн. (2/2 ход.)",
		"Координатор — время: 75.0% (30с) · токены: 100.0% (1000 (1/1 ход.))",
		"Разработчики — время: 25.0% (10с) · токены: 0.0% (0 (1/1 ход.))",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("true-zero agent compare missing %q\n%s", want, strings.Join(lines, "\n"))
		}
	}
}
