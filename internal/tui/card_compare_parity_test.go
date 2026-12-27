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

// TestCardCompareRealSQLiteAndCLIParity verifies end-to-end numerical parity
// between real SQLite-backed GET /v1/stats/requests/{id}, /acp/v1/requests/{id}/cards,
// GET /v1/stats/tasks/{card}?request_id={id}, and /acp/v1/requests/{id}/cards/{card}/transitions
// (the exact endpoints behind artelctl stats request/task and artelctl requests cards/transitions)
// and the rendered "Сравнение карточек" and "История карточки" screens in arteltui across:
//  1. A multi-card request with dependency wait, queue time, review return
//     (review -> development clearing candidate revision), verified acceptance,
//     reopen from done (done -> development), second verified acceptance, separate
//     developer time vs token leaders, higher coordinator effort/tokens, and
//     final revmux rounds (proving neither coordinator nor revmux is attributed
//     to cards).
//  2. An empty request (0 cards).
//  3. A single-card request (including Enter on len == 1 to open history).
//  4. A partial/legacy request with unfinished ongoing intervals (reconciled turn
//     with unknown duration & tokens, plus missing created_at yielding unknown
//     initial stage/queue/dependency wait).
func TestCardCompareRealSQLiteAndCLIParity(t *testing.T) {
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
	projID := seedProject(t, db, "Проект сравнения", filepath.Join(dir, "repo-cmp"), domain.ReviewModeRevmux, base)

	multiReqID, card1ID, card2ID := seedMultiCardComparisonRequest(t, db, projID, base)
	emptyReqID := seedRequestRecord(t, db, projID, "Пустой запрос без карточек", "in_progress", false, &base, &base, nil)
	singleReqID := seedSingleCardRequest(t, db, projID, base)
	partialReqID := seedPartialLegacyCardRequest(t, db, projID, base)

	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = api.Protect(parityOwnerToken, srv.Listener.Addr().String(), api.New(t.Context(), st))
	localtest.Start(t, srv)
	defer srv.Close()

	client, err := tui.NewClient(localtest.Daemon(t, srv.URL), parityOwnerToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	t.Run("multi_card_dependency_reopen_separate_leaders_and_non_attribution", func(t *testing.T) {
		checkMultiCardComparisonParity(t, srv.URL, client, multiReqID, card1ID, card2ID, base)
	})
	t.Run("empty_request_zero_cards_cli_parity", func(t *testing.T) {
		checkEmptyCardComparisonParity(t, srv.URL, client, emptyReqID, base)
	})
	t.Run("single_card_cli_parity", func(t *testing.T) {
		checkSingleCardComparisonParity(t, srv.URL, client, singleReqID, base)
	})
	t.Run("partial_legacy_cards_no_false_zeros", func(t *testing.T) {
		checkPartialCardComparisonParity(t, srv.URL, client, partialReqID, base)
	})
	t.Run("review_flow_two_returns_and_dep_revocation_cli_parity", func(t *testing.T) {
		rfReqID, rfCardA, rfCardB := seedReviewFlowComparisonRequest(t, db, projID, base)
		checkReviewFlowComparisonParity(t, srv.URL, client, rfReqID, rfCardA, rfCardB, base)
	})
}

func checkMultiCardComparisonParity(t *testing.T, baseURL string, client *tui.Client, multiReqID, card1ID, card2ID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+multiReqID, &cliReq)
	if len(cliReq.Cards) != 2 {
		t.Fatalf("expected 2 cards in CLI stats request, got %d", len(cliReq.Cards))
	}
	byID := map[string]store.RequestCardSummary{}
	for _, c := range cliReq.Cards {
		byID[c.CardID] = c
	}
	c1 := byID[card1ID]
	c2 := byID[card2ID]
	assertMultiCardSQLiteFixture(t, c1, c2)

	cc := client.FetchCardCompare(t.Context(), multiReqID, "Проект сравнения", "Сравнение карточек")
	if cc.MetricsError != "" || cc.MetricsCardsError != "" || cc.CardsError != "" {
		t.Fatalf("unexpected card compare errors: metrics=%q cardsMetrics=%q cards=%q",
			cc.MetricsError, cc.MetricsCardsError, cc.CardsError)
	}
	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(20 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewCardCompare, CardCompare: &cc})

	plain := strings.Join(tui.RenderPlainLines(s, 140, 36, base.Add(20*time.Minute)), "\n")
	flat := strings.Join(strings.Fields(plain), " ")

	c1Rev := c1.StageTime["review"]
	c2Rev := c2.StageTime["review"]
	for _, want := range []string{
		fmt.Sprintf("Координатор (запрос целиком, не входит в карточки): активно %s",
			tui.FormatReportDurationMS(cliReq.Effort.Coordinator.WallClockActiveMS)),
		fmt.Sprintf("Макс. акт. время разраб.: Ядро анализа — %s",
			tui.FormatReportDurationMS(c1.DeveloperEffort.WallClockActiveMS)),
		fmt.Sprintf("Макс. токены разраб.: Интеграция с проверкой — %d (%d/%d ход.)",
			*c2.Usage.TotalTokens.Total, c2.Usage.TotalTokens.ReportedTurns, c2.Usage.TotalTokens.TotalTurns),
		"1. [готова] Ядро анализа [макс. время]",
		fmt.Sprintf("Ожид. завис.: %s · Очередь: %s · Акт. разраб.: %s · Ревью карточки: %s",
			tui.FormatReportDurationMS(c1.DependencyWaitInPeriod.TotalMS),
			tui.FormatReportDurationMS(c1.QueueTimeInPeriod.TotalMS),
			tui.FormatReportDurationMS(c1.DeveloperEffort.WallClockActiveMS),
			tui.FormatReportDurationMS(c1Rev.TotalMS)),
		fmt.Sprintf("Возвраты: всего %d (с ревью %d) · Токены разраб.: %d (%d/%d ход.)",
			c1.Quality.ReworkReturns, c1.Quality.ReviewReturns,
			*c1.Usage.TotalTokens.Total, c1.Usage.TotalTokens.ReportedTurns, c1.Usage.TotalTokens.TotalTurns),
		"2. [готова] Интеграция с проверкой [макс. токены]",
		fmt.Sprintf("Ожид. завис. (1): %s · Очередь: %s · Акт. разраб.: %s · Ревью карточки: %s",
			tui.FormatReportDurationMS(c2.DependencyWaitInPeriod.TotalMS),
			tui.FormatReportDurationMS(c2.QueueTimeInPeriod.TotalMS),
			tui.FormatReportDurationMS(c2.DeveloperEffort.WallClockActiveMS),
			tui.FormatReportDurationMS(c2Rev.TotalMS)),
		fmt.Sprintf("Возвраты: всего %d (с ревью %d) · Токены разраб.: %d (%d/%d ход.)",
			c2.Quality.ReworkReturns, c2.Quality.ReviewReturns,
			*c2.Usage.TotalTokens.Total, c2.Usage.TotalTokens.ReportedTurns, c2.Usage.TotalTokens.TotalTurns),
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("CLI parity mismatch: missing %q in:\n%s", want, plain)
		}
	}
	// Coordinator tokens (40000) and revmux tokens (30000) must NEVER appear as card tokens.
	if strings.Contains(flat, "40000") || strings.Contains(flat, "30000") {
		t.Fatalf("coordinator or revmux tokens leaked into card comparison:\n%s", plain)
	}

	// Open Card 2 history from ViewCardCompare (Down -> Enter) and verify CLI parity
	// with GET /v1/stats/tasks/{card2}?request_id={req} and /transitions, then Esc back.
	s.HandleKey(tui.Key{Code: tui.KeyDown}, 36)
	entAct := s.HandleKey(tui.Key{Code: tui.KeyEnter}, 36)
	if entAct.Kind != tui.ActionFetchDetail || entAct.View != tui.ViewCardHistory || entAct.CardID != card2ID {
		t.Fatalf("expected Enter on Card 2 to open ViewCardHistory, got %+v", entAct)
	}
	checkMultiCardHistoryParity(t, baseURL, client, s, multiReqID, card2ID, cc.CardTitles, base)
	backAct := s.HandleKey(tui.Key{Code: tui.KeyEsc}, 36)
	if backAct.View != tui.ViewCardCompare || s.CurrentView().Kind != tui.ViewCardCompare ||
		s.CurrentView().CardCompare.SelectedCardID != card2ID {
		t.Fatalf("Esc from Card 2 history did not restore selection %s: act=%+v view=%s sel=%s",
			card2ID, backAct, s.CurrentView().Kind, s.CurrentView().CardCompare.SelectedCardID)
	}
}

func checkMultiCardHistoryParity(
	t *testing.T,
	baseURL string,
	client *tui.Client,
	s *tui.State,
	multiReqID, card2ID string,
	titles map[string]string,
	base time.Time,
) {
	t.Helper()
	var cliTask store.CardMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/tasks/"+card2ID+"?request_id="+multiReqID, &cliTask)
	var cliTrPage struct {
		Items     []domain.CardTransition `json:"items"`
		NextAfter int64                   `json:"next_after"`
	}
	fetchOwnerJSON(t, baseURL+"/acp/v1/requests/"+multiReqID+"/cards/"+card2ID+"/transitions?limit=50", &cliTrPage)
	if len(cliTrPage.Items) != 8 {
		t.Fatalf("expected 8 transitions for card2 in CLI, got %d", len(cliTrPage.Items))
	}

	ch := client.FetchCardHistoryWithOptions(t.Context(), multiReqID, card2ID, "Проект сравнения", "Сравнение карточек", tui.FetchCardHistoryOptions{
		IncludeTask:        true,
		IncludeTransitions: true,
		RequestState:       "done",
		CardTitle:          titles[card2ID],
		CardTitles:         titles,
	})
	if ch.TaskError != "" || ch.TransitionsError != "" || ch.TransitionsClipped {
		t.Fatalf("unexpected card2 history errors: task=%q trans=%q clipped=%t", ch.TaskError, ch.TransitionsError, ch.TransitionsClipped)
	}
	s.ApplyCardHistory(ch)
	plain := strings.Join(tui.RenderPlainLines(s, 140, 80, base.Add(20*time.Minute)), "\n")
	flat := strings.Join(strings.Fields(plain), " ")

	planned := cliTask.Flow.StageTime["planned"]
	dev := cliTask.Flow.StageTime["development"]
	rev := cliTask.Flow.StageTime["review"]
	for _, want := range []string{
		"ИСТОРИЯ КАРТОЧКИ — Интеграция с проверкой",
		fmt.Sprintf("Срок до завершения: %s", tui.FormatReportDurationMS(cliTask.Flow.LeadTimeMS)),
		"Зависимости (1): Ядро анализа",
		fmt.Sprintf("Ожид. завис.: %s · Очередь: %s · Акт. разраб.: %s · Ходы ACP: %d",
			tui.FormatReportDurationMS(cliTask.Flow.DependencyWaitInPeriod.TotalMS),
			tui.FormatReportDurationMS(cliTask.Flow.QueueTimeInPeriod.TotalMS),
			tui.FormatReportDurationMS(cliTask.DeveloperEffort.WallClockActiveMS),
			cliTask.Usage.ACPTurns),
		fmt.Sprintf("Токены разраб.: %d (%d/%d ход.)",
			*cliTask.Usage.TotalTokens.Total, cliTask.Usage.TotalTokens.ReportedTurns, cliTask.Usage.TotalTokens.TotalTurns),
		fmt.Sprintf("Запланирована: %s", tui.FormatReportDurationMS(planned.TotalMS)),
		fmt.Sprintf("Разработка: %s", tui.FormatReportDurationMS(dev.TotalMS)),
		fmt.Sprintf("Ревью карточки: %s", tui.FormatReportDurationMS(rev.TotalMS)),
		fmt.Sprintf("Отправок на ревью: %d · Возвраты: всего %d (с ревью %d) · не с 1-го раза",
			cliTask.Quality.ReviewSubmissions, cliTask.Quality.ReworkReturns, cliTask.Quality.ReviewReturns),
		"Повторные открытия (из «готова»): 1",
		parityCard2Ver1Rev + " — готова (v6",
		"[позже переоткрыта]",
		parityCard2Ver2Rev + " — готова (v9",
		"Переходы по стадиям (8):",
		"[возврат с ревью]",
		"[повторное открытие]",
		"рев. " + tui.ShortID(parityCard2CandRev) + " (кандидат)",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("Card 2 history CLI parity mismatch: missing %q in:\n%s", want, plain)
		}
	}
	// Candidate revision returned from review must NOT be listed as a verified revision,
	// and coordinator/revmux tokens must never leak into card history.
	if strings.Contains(flat, "• "+parityCard2CandRev) {
		t.Fatalf("returned candidate revision appeared as verified:\n%s", plain)
	}
	if strings.Contains(flat, "40000") || strings.Contains(flat, "30000") {
		t.Fatalf("coordinator or revmux tokens leaked into card history:\n%s", plain)
	}
}

func assertMultiCardSQLiteFixture(t *testing.T, c1, c2 store.RequestCardSummary) {
	t.Helper()
	if c1.DeveloperEffort.WallClockActiveMS == nil || c2.DeveloperEffort.WallClockActiveMS == nil ||
		*c1.DeveloperEffort.WallClockActiveMS <= *c2.DeveloperEffort.WallClockActiveMS {
		t.Fatalf("expected card1 active > card2 active: c1=%+v c2=%+v", c1.DeveloperEffort, c2.DeveloperEffort)
	}
	if c1.Usage.TotalTokens.Total == nil || c2.Usage.TotalTokens.Total == nil ||
		*c2.Usage.TotalTokens.Total <= *c1.Usage.TotalTokens.Total {
		t.Fatalf("expected card2 tokens > card1 tokens: c1=%+v c2=%+v", c1.Usage.TotalTokens, c2.Usage.TotalTokens)
	}
	if c2.DependencyWaitInPeriod.TotalMS == nil || *c2.DependencyWaitInPeriod.TotalMS <= 0 {
		t.Fatalf("expected positive dependency wait on card2, got %+v", c2.DependencyWaitInPeriod)
	}
	if c2.QueueTimeInPeriod.TotalMS == nil || *c2.QueueTimeInPeriod.TotalMS <= 0 {
		t.Fatalf("expected positive queue wait on card2, got %+v", c2.QueueTimeInPeriod)
	}
	if c2.Quality.ReviewReturns != 1 || c2.Quality.ReworkReturns != 2 {
		t.Fatalf("expected card2 review_returns=1 rework_returns=2 (including reopen from done), got %+v", c2.Quality)
	}
}

func checkEmptyCardComparisonParity(t *testing.T, baseURL string, client *tui.Client, emptyReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+emptyReqID, &cliReq)
	if len(cliReq.Cards) != 0 {
		t.Fatalf("expected 0 cards, got %d", len(cliReq.Cards))
	}
	cc := client.FetchCardCompare(t.Context(), emptyReqID, "Проект сравнения", "Пустой запрос без карточек")
	if cc.MetricsError != "" || cc.MetricsCardsError != "" || cc.CardsError != "" {
		t.Fatalf("unexpected errors on empty request: %+v", cc)
	}
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewCardCompare, CardCompare: &cc})
	plain := strings.Join(tui.RenderPlainLines(s, 120, 26, base.Add(20*time.Minute)), "\n")
	if !strings.Contains(plain, "Карточки (0):") || !strings.Contains(plain, "Карточек в запросе пока нет.") {
		t.Fatalf("empty request did not render clean empty state:\n%s", plain)
	}
}

func checkSingleCardComparisonParity(t *testing.T, baseURL string, client *tui.Client, singleReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+singleReqID, &cliReq)
	if len(cliReq.Cards) != 1 {
		t.Fatalf("expected 1 card, got %d", len(cliReq.Cards))
	}
	cc := client.FetchCardCompare(t.Context(), singleReqID, "Проект сравнения", "Одна карточка")
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewCardCompare, CardCompare: &cc})
	flat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s, 130, 28, base.Add(20*time.Minute)), "\n")), " ")
	c := cliReq.Cards[0]
	for _, want := range []string{
		"Карточки (1):",
		"1. [готова] Одиночная задача [макс. время] [макс. токены]",
		fmt.Sprintf("Акт. разраб.: %s", tui.FormatReportDurationMS(c.DeveloperEffort.WallClockActiveMS)),
		fmt.Sprintf("Токены разраб.: %d (1/1 ход.)", *c.Usage.TotalTokens.Total),
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("single-card parity mismatch: missing %q in:\n%s", want, flat)
		}
	}

	// Enter on a single-card ViewCardCompare opens its history and matches stats task + transitions.
	ent := s.HandleKey(tui.Key{Code: tui.KeyEnter}, 28)
	if ent.Kind != tui.ActionFetchDetail || ent.View != tui.ViewCardHistory || ent.CardID != c.CardID {
		t.Fatalf("Enter on single card failed to open history: %+v", ent)
	}
	var cliTask store.CardMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/tasks/"+c.CardID+"?request_id="+singleReqID, &cliTask)
	ch := client.FetchCardHistory(t.Context(), singleReqID, c.CardID, cc.CardTitles[c.CardID], "Проект сравнения", "Одна карточка", "done")
	if ch.TaskError != "" || ch.TransitionsError != "" {
		t.Fatalf("unexpected single-card history error: %+v", ch)
	}
	s.ApplyCardHistory(ch)
	hFlat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s, 130, 50, base.Add(20*time.Minute)), "\n")), " ")
	for _, want := range []string{
		"ИСТОРИЯ КАРТОЧКИ — Одиночная задача",
		fmt.Sprintf("Срок до завершения: %s", tui.FormatReportDurationMS(cliTask.Flow.LeadTimeMS)),
		"Отправок на ревью: 1 · Возвраты: всего 0 (с ревью 0) · принята с 1-го раза",
		"Повторные открытия (из «готова»): 0",
		paritySingleVerRev + " — готова (v4",
		"Переходы по стадиям (3):",
	} {
		if !strings.Contains(hFlat, want) {
			t.Fatalf("single-card history parity mismatch: missing %q in:\n%s", want, hFlat)
		}
	}
}

func checkPartialCardComparisonParity(t *testing.T, baseURL string, client *tui.Client, partialReqID string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+partialReqID, &cliReq)
	if len(cliReq.Cards) != 2 {
		t.Fatalf("expected 2 partial cards, got %d", len(cliReq.Cards))
	}
	c1, c2 := cliReq.Cards[0], cliReq.Cards[1]
	if c1.DeveloperEffort.WallClockActiveMS != nil || c1.Usage.TotalTokens.Total != nil || c1.QueueTimeInPeriod.TotalMS != nil {
		t.Fatalf("expected unknown/nil fields on legacy card1: effort=%+v usage=%+v queue=%+v",
			c1.DeveloperEffort, c1.Usage.TotalTokens, c1.QueueTimeInPeriod)
	}
	if c2.DependencyWaitInPeriod.TotalMS != nil || c2.DeveloperEffort.UnknownDurationTurns != 1 || c2.Usage.TotalTokens.MissingTurns != 1 {
		t.Fatalf("expected unknown dep wait and partial effort/tokens on legacy card2: dep=%+v effort=%+v usage=%+v",
			c2.DependencyWaitInPeriod, c2.DeveloperEffort, c2.Usage.TotalTokens)
	}
	cc := client.FetchCardCompare(t.Context(), partialReqID, "Проект сравнения", "Частичные данные")
	s := tui.NewState(baseURL)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewCardCompare, CardCompare: &cc})
	flat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s, 140, 32, base.Add(20*time.Minute)), "\n")), " ")
	for _, want := range []string{
		"Макс. акт. время разраб.: Зависимая с част. покрытием — 30с (по изв.; неполн./неизв. у 2 из 2 карт.)",
		"Макс. токены разраб.: Зависимая с част. покрытием — 1200 (1/2 ход.) (по учтённым; неполн./неизв. у 2 из 2 карт.)",
		"Ожид. завис.: 0с · Очередь: неизв. · Акт. разраб.: неизв. (неизв. ход.: 1)",
		"Токены разраб.: неизв. (0/1 ход.)",
		"Ожид. завис. (1): неизв. · Очередь: неизв. · Акт. разраб.: 30с (неполн., без 1 ход.)",
		"Токены разраб.: 1200 (неполн.: 1/2 ход.)",
	} {
		if !strings.Contains(flat, want) {
			t.Fatalf("partial/legacy parity mismatch: missing %q in:\n%s", want, flat)
		}
	}

	// Open history for unfinished partial-coverage Card 2 (missing created_at, ongoing development stage).
	s.HandleKey(tui.Key{Code: tui.KeyDown}, 32)
	ent := s.HandleKey(tui.Key{Code: tui.KeyEnter}, 32)
	if ent.View != tui.ViewCardHistory || ent.CardID != c2.CardID {
		t.Fatalf("expected ViewCardHistory for partial card2, got %+v", ent)
	}
	var cliTask store.CardMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/tasks/"+c2.CardID+"?request_id="+partialReqID, &cliTask)
	ch := client.FetchCardHistoryWithOptions(t.Context(), partialReqID, c2.CardID, "Проект сравнения", "Частичные данные", tui.FetchCardHistoryOptions{
		IncludeTask:        true,
		IncludeTransitions: true,
		RequestState:       "in_progress",
		CardTitle:          cc.CardTitles[c2.CardID],
		CardTitles:         cc.CardTitles,
	})
	if ch.TaskError != "" || ch.TransitionsError != "" {
		t.Fatalf("unexpected partial card2 history errors: %+v", ch)
	}
	s.ApplyCardHistory(ch)
	hPlain := strings.Join(tui.RenderPlainLines(s, 140, 60, base.Add(20*time.Minute)), "\n")
	hFlat := strings.Join(strings.Fields(hPlain), " ")
	chDevTotalMS := assertOngoingDevelopmentParity(t, cliTask, ch)
	for _, want := range []string{
		"ИСТОРИЯ КАРТОЧКИ — Зависимая с част. покрытием",
		"Стадия: разработка · Открыта: неизв. (незавершённый интервал)",
		"Зависимости (1): Наследие без дат",
		"Ожид. завис.: неизв. · Очередь: неизв. · Акт. разраб.: 30с (неполн., без 1 ход.)",
		"Токены разраб.: 1200 (неполн.: 1/2 ход.)",
		"Запланирована: неизв.",
		fmt.Sprintf("Разработка: %s (идёт сейчас)", tui.FormatReportDurationMS(chDevTotalMS)),
		"Подтверждённых ревизий не записано.",
		"0. Начальная стадия «запланирована» · длит. неизв. (нет даты создания)",
		"Переходы по стадиям (1):",
		"(идёт сейчас)",
	} {
		if !strings.Contains(hFlat, want) {
			t.Fatalf("partial/ongoing card2 history mismatch: missing %q in:\n%s", want, hPlain)
		}
	}
}

func assertOngoingDevelopmentParity(t *testing.T, cliTask store.CardMetricsReport, ch tui.CardHistoryDetail) *int64 {
	t.Helper()
	if ch.TaskMetrics == nil {
		t.Fatalf("expected CardHistory.TaskMetrics to be populated")
	}
	cliDevStage := cliTask.Flow.StageTime["development"]
	chDevStage := ch.TaskMetrics.Flow.StageTime["development"]
	if cliDevStage.TotalMS == nil || chDevStage.TotalMS == nil {
		t.Fatalf("expected known ongoing development duration: cli=%+v tui=%+v", cliDevStage, chDevStage)
	}
	cliAsOf, err := time.Parse(time.RFC3339Nano, cliTask.Window.AsOf)
	if err != nil {
		t.Fatalf("parse cliTask Window.AsOf %q: %v", cliTask.Window.AsOf, err)
	}
	chAsOf, err := time.Parse(time.RFC3339Nano, ch.TaskMetrics.Window.AsOf)
	if err != nil {
		t.Fatalf("parse ch.TaskMetrics Window.AsOf %q: %v", ch.TaskMetrics.Window.AsOf, err)
	}
	expectedDeltaMS := chAsOf.Sub(cliAsOf).Milliseconds()
	actualDeltaMS := *chDevStage.TotalMS - *cliDevStage.TotalMS
	// The two live HTTP reads are sequential, so an open interval grows by the
	// elapsed window.as_of difference (within ±1ms integer millisecond rounding).
	if expectedDeltaMS < 0 || actualDeltaMS < expectedDeltaMS-1 || actualDeltaMS > expectedDeltaMS+1 {
		t.Fatalf("ongoing development duration mismatch: cli=%dms (as_of=%s) tui=%dms (as_of=%s) expected_delta=%dms actual_delta=%dms",
			*cliDevStage.TotalMS, cliTask.Window.AsOf, *chDevStage.TotalMS, ch.TaskMetrics.Window.AsOf, expectedDeltaMS, actualDeltaMS)
	}
	return chDevStage.TotalMS
}

const (
	parityCard1VerRev  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	parityCard2CandRev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	parityCard2Ver1Rev = "cccccccccccccccccccccccccccccccccccccccc"
	parityCard2Ver2Rev = "dddddddddddddddddddddddddddddddddddddddd"
	paritySingleVerRev = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
)

type seededTransitionStep struct {
	from, to, action, createdAt, rev, author, reason string
}

func seedCardWithSteps(t *testing.T, db *sql.DB, reqID, title, finalState string, deps []string, created *time.Time, steps []seededTransitionStep) string {
	t.Helper()
	cardID := uuid.NewV4().String()
	if deps == nil {
		deps = []string{}
	}
	finalRev := ""
	if len(steps) > 0 {
		finalRev = steps[len(steps)-1].rev
	}
	cardRec, err := json.Marshal(domain.RequestCard{
		ID: cardID, RequestID: reqID, Title: title, Developer: cardID,
		DependsOn: deps, State: finalState, Revision: finalRev, Version: int64(len(steps) + 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	var createdVal any
	if created != nil {
		createdVal = created.UTC().Format(time.RFC3339Nano)
	}
	if _, err := db.ExecContext(t.Context(),
		`INSERT INTO request_cards(id,request_id,record,created_at) VALUES(?,?,?,?)`,
		cardID, reqID, string(cardRec), createdVal); err != nil {
		t.Fatal(err)
	}
	for i, st := range steps {
		author := st.author
		switch author {
		case "dev":
			author = cardID
		case "":
			author = domain.Coordinator
		}
		trRec, err := json.Marshal(domain.CardTransition{
			RequestID: reqID, CardID: cardID,
			From: st.from, To: st.to, Action: st.action, Revision: st.rev,
			Version: int64(i + 2), Author: author, Reason: st.reason, CreatedAt: st.createdAt,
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

func seedMultiCardComparisonRequest(t *testing.T, db *sql.DB, projID string, base time.Time) (reqID, card1ID, card2ID string) {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(15 * time.Minute)
	reqID = seedRequestRecord(t, db, projID, "Сравнение карточек", "done", true, &base, &started, &completed)

	c1Created := base.Add(20 * time.Second)
	card1ID = seedCardWithSteps(t, db, reqID, "Ядро анализа", "done", nil, &c1Created, []seededTransitionStep{
		{from: "planned", to: "development", createdAt: base.Add(30 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", createdAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), rev: parityCard1VerRev, author: "dev"},
		{from: "review", to: "done", createdAt: base.Add(4*time.Minute + 20*time.Second).Format(time.RFC3339Nano), rev: parityCard1VerRev, author: domain.Coordinator, reason: "Принято"},
	})

	// Card 2 depends on Card 1: created at +25s, waits on dep until Card 1 finishes (+4m20s),
	// waits in queue until +4m50s, goes to review (candidate rev), returns review -> development,
	// resubmits and accepted done (ver1), then reopened done -> development after revmux,
	// and accepted done again (ver2).
	c2Created := base.Add(25 * time.Second)
	card2ID = seedCardWithSteps(t, db, reqID, "Интеграция с проверкой", "done", []string{card1ID}, &c2Created, []seededTransitionStep{
		{from: "planned", to: "development", createdAt: base.Add(4*time.Minute + 50*time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", createdAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), rev: parityCard2CandRev, author: "dev"},
		{from: "review", to: "development", createdAt: base.Add(6*time.Minute + 30*time.Second).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Добавить проверку граничного случая"},
		{from: "development", to: "review", createdAt: base.Add(7 * time.Minute).Format(time.RFC3339Nano), rev: parityCard2Ver1Rev, author: "dev"},
		{from: "review", to: "done", createdAt: base.Add(7*time.Minute + 40*time.Second).Format(time.RFC3339Nano), rev: parityCard2Ver1Rev, author: domain.Coordinator, reason: "Принято до revmux"},
		{from: "done", to: "development", createdAt: base.Add(10 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Повторное открытие по итогам revmux"},
		{from: "development", to: "review", createdAt: base.Add(10*time.Minute + 30*time.Second).Format(time.RFC3339Nano), rev: parityCard2Ver2Rev, author: "dev"},
		{from: "review", to: "done", createdAt: base.Add(11 * time.Minute).Format(time.RFC3339Nano), rev: parityCard2Ver2Rev, author: domain.Coordinator, reason: "Принято повторно"},
	})

	// Coordinator turns (huge duration 6m and 40000 tokens — must NOT be attributed to any card!).
	coordEnd := base.Add(6*time.Minute + 15*time.Second)
	coordTok := int64(40000)
	seedTurn(t, db, projID, reqID, domain.Coordinator, domain.Coordinator, nil, base.Add(15*time.Second), &coordEnd, nil, nil, 0, &coordTok)

	// Card 1 developer turn: 3m 20s active (LONGEST active time), 4500 tokens.
	c1End := base.Add(3*time.Minute + 55*time.Second)
	c1Tok := int64(4500)
	seedTurn(t, db, projID, reqID, card1ID, "developer", &card1ID, base.Add(35*time.Second), &c1End, nil, nil, 0, &c1Tok)

	// Card 2 developer turns: 1m + 20s + 20s = 1m 40s active (shorter than Card 1), 15000 tokens (HIGHEST tokens).
	c2End1 := base.Add(5*time.Minute + 55*time.Second)
	c2Tok1 := int64(6000)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(4*time.Minute+55*time.Second), &c2End1, nil, nil, 0, &c2Tok1)

	c2End2 := base.Add(6*time.Minute + 55*time.Second)
	c2Tok2 := int64(5000)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(6*time.Minute+35*time.Second), &c2End2, nil, nil, 0, &c2Tok2)

	c2End3 := base.Add(10*time.Minute + 25*time.Second)
	c2Tok3 := int64(4000)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(10*time.Minute+5*time.Second), &c2End3, nil, nil, 0, &c2Tok3)

	// Final revmux round with 30000 tokens — must stay separate from cards!
	revDur := int64(45_000)
	revTok := int64(30000)
	seedReviewRound(t, db, reqID, 1, "hybrid", domain.RequestReviewPassed, 0, base.Add(12*time.Minute), base.Add(12*time.Minute+50*time.Second), &revDur, &revTok)
	return reqID, card1ID, card2ID
}

func seedSingleCardRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(3 * time.Minute)
	reqID := seedRequestRecord(t, db, projID, "Одна карточка", "done", false, &base, &started, &completed)
	cCreated := base.Add(10 * time.Second)
	cardID := seedCardWithSteps(t, db, reqID, "Одиночная задача", "done", nil, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", createdAt: base.Add(20 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", createdAt: base.Add(1*time.Minute + 20*time.Second).Format(time.RFC3339Nano), rev: paritySingleVerRev, author: "dev"},
		{from: "review", to: "done", createdAt: base.Add(1*time.Minute + 35*time.Second).Format(time.RFC3339Nano), rev: paritySingleVerRev, author: domain.Coordinator, reason: "Принято"},
	})
	end := base.Add(1*time.Minute + 15*time.Second)
	tok := int64(2750)
	seedTurn(t, db, projID, reqID, cardID, "developer", &cardID, base.Add(25*time.Second), &end, nil, nil, 0, &tok)
	return reqID
}

func seedPartialLegacyCardRequest(t *testing.T, db *sql.DB, projID string, base time.Time) string {
	t.Helper()
	reqID := seedRequestRecord(t, db, projID, "Частичные данные", "in_progress", false, &base, nil, nil)
	// Legacy card 1: nil created_at (unknown queue wait, 0 dep wait) and reconciled turn (unknown duration & nil tokens).
	card1ID := seedCardWithSteps(t, db, reqID, "Наследие без дат", "development", nil, nil, []seededTransitionStep{
		{from: "planned", to: "development", createdAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano), author: "dev"},
	})
	rec1 := base.Add(2 * time.Minute)
	seedTurn(t, db, projID, reqID, card1ID, "developer", &card1ID, base.Add(1*time.Minute+5*time.Second), nil, &rec1, nil, 0, nil)

	// Legacy card 2: depends on card 1 with nil created_at (unknown dep & queue wait),
	// 1 known turn (30s, 1200 tokens) + 1 reconciled turn (unknown duration & nil tokens) -> partial coverage.
	card2ID := seedCardWithSteps(t, db, reqID, "Зависимая с част. покрытием", "development", []string{card1ID}, nil, []seededTransitionStep{
		{from: "planned", to: "development", createdAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), author: "dev"},
	})
	end2 := base.Add(2*time.Minute + 35*time.Second)
	tok2 := int64(1200)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(2*time.Minute+5*time.Second), &end2, nil, nil, 0, &tok2)
	rec2 := base.Add(3 * time.Minute)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(2*time.Minute+40*time.Second), nil, &rec2, nil, 0, nil)
	return reqID
}

func seedReviewFlowComparisonRequest(t *testing.T, db *sql.DB, projID string, base time.Time) (reqID, cardA, cardB string) {
	t.Helper()
	started := base.Add(5 * time.Second)
	completed := base.Add(10 * time.Minute)
	reqID = seedRequestRecord(t, db, projID, "Сравнение review_flow_v1", "done", false, &base, &started, &completed)
	if _, err := db.ExecContext(t.Context(), `UPDATE work_requests SET record=json_set(record,'$.protocol_version',?) WHERE id=?`, domain.RequestProtocolReviewFlow, reqID); err != nil {
		t.Fatal(err)
	}
	shaA1 := strings.Repeat("1", 40)
	shaA2 := strings.Repeat("2", 40)
	shaA3 := strings.Repeat("3", 40)
	shaB1 := strings.Repeat("4", 40)
	cCreated := base.Add(10 * time.Second)
	// Card A: 2 returns from review, 2 resubmissions -> 3 submissions, 2 review returns, 2 rework returns, 1 completion.
	cardA = seedCardWithSteps(t, db, reqID, "RF Карта А", "done", nil, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(20 * time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(1 * time.Minute).Format(time.RFC3339Nano), rev: shaA1, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionRework, createdAt: base.Add(2 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Правка 1"},
		{from: "review", to: "review", action: domain.CardTransitionActionResubmit, createdAt: base.Add(3 * time.Minute).Format(time.RFC3339Nano), rev: shaA2, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(4 * time.Minute).Format(time.RFC3339Nano), rev: shaA2, author: domain.Coordinator, reason: "Принята 1"},
		{from: "review", to: "review", action: domain.CardTransitionActionRework, createdAt: base.Add(5 * time.Minute).Format(time.RFC3339Nano), author: domain.Coordinator, reason: "Правка 2"},
		{from: "review", to: "review", action: domain.CardTransitionActionResubmit, createdAt: base.Add(6 * time.Minute).Format(time.RFC3339Nano), rev: shaA3, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(7 * time.Minute).Format(time.RFC3339Nano), rev: shaA3, author: domain.Coordinator, reason: "Принята 2"},
		{from: "review", to: "done", action: domain.CardTransitionActionCloseDone, createdAt: completed.Format(time.RFC3339Nano), rev: shaA3, author: domain.Coordinator, reason: "Закрыто"},
	})
	// Card B: depends on A; planned until T=7m30s (waits [10s,4m] + [5m,7m] = 5m50s, queue [4m,5m] + [7m,7m30s] = 1m30s).
	cardB = seedCardWithSteps(t, db, reqID, "RF Карта Б", "done", []string{cardA}, &cCreated, []seededTransitionStep{
		{from: "planned", to: "development", action: domain.CardTransitionActionStart, createdAt: base.Add(7*time.Minute + 30*time.Second).Format(time.RFC3339Nano), author: "dev"},
		{from: "development", to: "review", action: domain.CardTransitionActionSubmit, createdAt: base.Add(8 * time.Minute).Format(time.RFC3339Nano), rev: shaB1, author: "dev"},
		{from: "review", to: "review", action: domain.CardTransitionActionAccept, createdAt: base.Add(9 * time.Minute).Format(time.RFC3339Nano), rev: shaB1, author: domain.Coordinator, reason: "Принята Б"},
		{from: "review", to: "done", action: domain.CardTransitionActionCloseDone, createdAt: completed.Format(time.RFC3339Nano), rev: shaB1, author: domain.Coordinator, reason: "Закрыто"},
	})
	return reqID, cardA, cardB
}

func checkReviewFlowComparisonParity(t *testing.T, baseURL string, client *tui.Client, reqID, cardA, cardB string, base time.Time) {
	t.Helper()
	var cliReq store.RequestMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/requests/"+reqID, &cliReq)
	var cliTaskA store.CardMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/tasks/"+cardA+"?request_id="+reqID, &cliTaskA)
	var cliTaskB store.CardMetricsReport
	fetchOwnerJSON(t, baseURL+"/v1/stats/tasks/"+cardB+"?request_id="+reqID, &cliTaskB)

	if cliTaskA.Quality.ReviewSubmissions != 3 || cliTaskA.Quality.ReviewReturns != 2 || cliTaskA.Quality.ReworkReturns != 2 {
		t.Fatalf("unexpected CLI Card A quality: %+v", cliTaskA.Quality)
	}
	if cliTaskA.Flow.StageTime["review"].TotalMS == nil || *cliTaskA.Flow.StageTime["review"].TotalMS != 540_000 {
		t.Fatalf("Card A continuous review duration mismatch: %+v", cliTaskA.Flow.StageTime["review"])
	}
	if cliTaskB.Flow.DependencyWaitInPeriod.TotalMS == nil || *cliTaskB.Flow.DependencyWaitInPeriod.TotalMS != 350_000 ||
		cliTaskB.Flow.QueueTimeInPeriod.TotalMS == nil || *cliTaskB.Flow.QueueTimeInPeriod.TotalMS != 90_000 {
		t.Fatalf("Card B dep/queue before+after revocation mismatch: dep=%+v queue=%+v",
			cliTaskB.Flow.DependencyWaitInPeriod, cliTaskB.Flow.QueueTimeInPeriod)
	}

	// Verify CardCompare and CardHistory CLI <-> TUI parity.
	cc := client.FetchCardCompare(t.Context(), reqID, "Проект сравнения", "Сравнение review_flow_v1")
	if cc.MetricsError != "" || cc.MetricsCardsError != "" || cc.CardsError != "" {
		t.Fatalf("unexpected card compare errors: %+v", cc)
	}
	s := tui.NewState(baseURL)
	s.HasSnapshot = true
	s.Status = tui.StatusFresh
	s.Snapshot.FetchedAt = base.Add(15 * time.Minute)
	s.Views = append(s.Views, tui.ViewFrame{Kind: tui.ViewCardCompare, CardCompare: &cc})
	cmpFlat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s, 140, 36, base.Add(15*time.Minute)), "\n")), " ")
	for _, want := range []string{"RF Карта А", "RF Карта Б", "9м 00с", "5м 50с"} {
		if !strings.Contains(cmpFlat, want) {
			t.Fatalf("card compare CLI<->TUI parity missing %q in:\n%s", want, cmpFlat)
		}
	}

	ch := client.FetchCardHistory(t.Context(), reqID, cardA, "RF Карта А", "Проект сравнения", "Сравнение review_flow_v1", "done")
	if ch.TaskError != "" || ch.TransitionsError != "" {
		t.Fatalf("unexpected card history errors: %+v", ch)
	}
	s2 := tui.NewState(baseURL)
	s2.Views = append(s2.Views, tui.ViewFrame{Kind: tui.ViewCardHistory, CardHistory: &ch})
	histFlat := strings.Join(strings.Fields(strings.Join(tui.RenderPlainLines(s2, 140, 80, base.Add(15*time.Minute)), "\n")), " ")
	for _, want := range []string{
		"Отправок на ревью: 3 · Возвраты: всего 2 (с ревью 2) · не с 1-го раза",
		"Повторные открытия (из «готова»): 0",
		"Ревью карточки: 9м 00с",
		"[возврат с ревью]",
		"[повторная сдача]",
		"[промежут. приёмка]",
		"[закрытие запроса]",
	} {
		if !strings.Contains(histFlat, want) {
			t.Fatalf("card history CLI<->TUI parity missing %q in:\n%s", want, histFlat)
		}
	}
}
