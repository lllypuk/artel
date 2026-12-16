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

	_ "modernc.org/sqlite"

	"github.com/lllypuk/artel/internal/api"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

// TestCardCompareRealSQLiteAndCLIParity verifies end-to-end numerical parity
// between real SQLite-backed GET /v1/stats/requests/{id} + /acp/v1/requests/{id}/cards
// (the exact endpoints behind artelctl stats request and artelctl requests cards)
// and the rendered "Сравнение карточек" screen in arteltui across:
//  1. A multi-card request with dependency wait, queue time, review return
//     (review -> development), reopen from done (done -> development), separate
//     developer time vs token leaders, higher coordinator effort/tokens, and
//     final revmux rounds (proving neither coordinator nor revmux is attributed
//     to cards).
//  2. An empty request (0 cards).
//  3. A single-card request.
//  4. A partial/legacy request (reconciled turn with unknown duration & tokens,
//     plus a card missing created_at yielding unknown queue/dependency wait).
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
	srv.Start()
	defer srv.Close()

	client, err := tui.NewClient(srv.URL, parityOwnerToken)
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
}

func seedCardWithDeps(t *testing.T, db *sql.DB, reqID, title, finalState string, deps []string, created *time.Time, steps [][3]string) string {
	t.Helper()
	cardID := uuid.NewV4().String()
	if deps == nil {
		deps = []string{}
	}
	cardRec, err := json.Marshal(domain.RequestCard{
		ID: cardID, RequestID: reqID, Title: title, Developer: cardID,
		DependsOn: deps, State: finalState, Version: int64(len(steps) + 1),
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

func seedMultiCardComparisonRequest(t *testing.T, db *sql.DB, projID string, base time.Time) (reqID, card1ID, card2ID string) {
	t.Helper()
	started := base.Add(10 * time.Second)
	completed := base.Add(15 * time.Minute)
	reqID = seedRequestRecord(t, db, projID, "Сравнение карточек", "done", true, &base, &started, &completed)

	c1Created := base.Add(20 * time.Second)
	card1ID = seedCardWithDeps(t, db, reqID, "Ядро анализа", "done", nil, &c1Created, [][3]string{
		{"planned", "development", base.Add(30 * time.Second).Format(time.RFC3339Nano)},
		{"development", "review", base.Add(4 * time.Minute).Format(time.RFC3339Nano)},
		{"review", "done", base.Add(4*time.Minute + 20*time.Second).Format(time.RFC3339Nano)},
	})

	// Card 2 depends on Card 1: created at +25s, waits on dep until Card 1 finishes (+4m20s),
	// waits in queue until +4m50s, goes to review, returns review -> development, accepted done,
	// then reopened done -> development after revmux, and accepted done again.
	c2Created := base.Add(25 * time.Second)
	card2ID = seedCardWithDeps(t, db, reqID, "Интеграция с проверкой", "done", []string{card1ID}, &c2Created, [][3]string{
		{"planned", "development", base.Add(4*time.Minute + 50*time.Second).Format(time.RFC3339Nano)},
		{"development", "review", base.Add(6 * time.Minute).Format(time.RFC3339Nano)},
		{"review", "development", base.Add(6*time.Minute + 30*time.Second).Format(time.RFC3339Nano)},
		{"development", "review", base.Add(7 * time.Minute).Format(time.RFC3339Nano)},
		{"review", "done", base.Add(7*time.Minute + 40*time.Second).Format(time.RFC3339Nano)},
		{"done", "development", base.Add(10 * time.Minute).Format(time.RFC3339Nano)},
		{"development", "review", base.Add(10*time.Minute + 30*time.Second).Format(time.RFC3339Nano)},
		{"review", "done", base.Add(11 * time.Minute).Format(time.RFC3339Nano)},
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
	cardID := seedCardWithDeps(t, db, reqID, "Одиночная задача", "done", nil, &cCreated, [][3]string{
		{"planned", "development", base.Add(20 * time.Second).Format(time.RFC3339Nano)},
		{"development", "review", base.Add(1*time.Minute + 20*time.Second).Format(time.RFC3339Nano)},
		{"review", "done", base.Add(1*time.Minute + 35*time.Second).Format(time.RFC3339Nano)},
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
	card1ID := seedCardWithDeps(t, db, reqID, "Наследие без дат", "development", nil, nil, [][3]string{
		{"planned", "development", base.Add(1 * time.Minute).Format(time.RFC3339Nano)},
	})
	rec1 := base.Add(2 * time.Minute)
	seedTurn(t, db, projID, reqID, card1ID, "developer", &card1ID, base.Add(1*time.Minute+5*time.Second), nil, &rec1, nil, 0, nil)

	// Legacy card 2: depends on card 1 with nil created_at (unknown dep & queue wait),
	// 1 known turn (30s, 1200 tokens) + 1 reconciled turn (unknown duration & nil tokens) -> partial coverage.
	card2ID := seedCardWithDeps(t, db, reqID, "Зависимая с част. покрытием", "development", []string{card1ID}, nil, [][3]string{
		{"planned", "development", base.Add(2 * time.Minute).Format(time.RFC3339Nano)},
	})
	end2 := base.Add(2*time.Minute + 35*time.Second)
	tok2 := int64(1200)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(2*time.Minute+5*time.Second), &end2, nil, nil, 0, &tok2)
	rec2 := base.Add(3 * time.Minute)
	seedTurn(t, db, projID, reqID, card2ID, "developer", &card2ID, base.Add(2*time.Minute+40*time.Second), nil, &rec2, nil, 0, nil)
	return reqID
}
