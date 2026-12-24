package tui

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/localtest"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const (
	testCardA = "11111111-1111-4111-8111-111111111111"
	testCardB = "22222222-2222-4222-8222-222222222222"
	testCardC = "33333333-3333-4333-8333-333333333333"
	testCardD = "44444444-4444-4444-8444-444444444444"
)

func makeStageMap(review store.StageTimeMetric, includeReview bool) map[string]store.StageTimeMetric {
	zero := int64(0)
	m := map[string]store.StageTimeMetric{
		"planned":      {TotalMS: &zero, KnownCards: 1},
		"development":  {TotalMS: &zero, KnownCards: 1},
		"testing":      {TotalMS: &zero},
		"pull_request": {TotalMS: &zero},
		"release":      {TotalMS: &zero},
	}
	if includeReview {
		m["review"] = review
	}
	return m
}

// TestCardCompareLeadersEmptySingleAndPartialData protects against visible
// failures where:
//   - empty (0 cards), single-card, or partial/unknown/unavailable/overflow
//     requests render false zeros ("0с") or fabricate an unconditional leader
//     when another card has missing coverage;
//   - coordinator effort is mixed into developer leaders;
//   - long Russian titles with ANSI/OSC/BiDi escapes or owner bearer tokens
//     leak or exceed a narrow 58x18 screen.
func TestCardCompareLeadersEmptySingleAndPartialData(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	t.Run("empty_cards_list", func(t *testing.T) {
		s := NewState("http://127.0.0.1:7331")
		s.HasSnapshot = true
		s.Status = StatusFresh
		s.Snapshot.FetchedAt = now
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewCardCompare,
			CardCompare: &CardCompareDetail{
				RequestID:   testLiveReqID,
				ProjectName: "Альфа",
				RequestGoal: "Пустой запрос",
				Loaded:      true,
				CardsLoaded: true,
				Metrics: &store.RequestMetricsReport{
					ProjectID: testProjID,
					RequestID: testLiveReqID,
					Window:    store.MetricsWindow{AsOf: asOf},
					Flow:      store.RequestFlow{State: "in_progress"},
					Effort: store.RoleEffortSummary{
						Coordinator: store.EffortMetric{WallClockActiveMS: ptrInt64(15_000), KnownDurationTurns: 1},
					},
					Cards: []store.RequestCardSummary{},
				},
			},
		})
		plain := strings.Join(RenderPlainLines(s, 120, 28, now), "\n")
		for _, want := range []string{
			"СРАВНЕНИЕ КАРТОЧЕК",
			"карточек: 0",
			"координатор и финальный revmux не распределяются по карточкам",
			"Карточки (0):",
			"Карточек в запросе пока нет.",
		} {
			if !strings.Contains(plain, want) {
				t.Fatalf("missing %q in empty card compare:\n%s", want, plain)
			}
		}
	})

	t.Run("single_card_zero_vs_subsecond_and_security_narrow", func(t *testing.T) {
		s := NewState("http://127.0.0.1:7331")
		s.Secret = testSecretToken
		s.HasSnapshot = true
		s.Status = StatusFresh
		s.Snapshot.FetchedAt = now
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewCardCompare,
			CardCompare: &CardCompareDetail{
				RequestID:   testDoneReqID,
				ProjectName: "Альфа \x1b]0;HIJACK\x07",
				RequestGoal: "Секрет " + testSecretToken,
				Loaded:      true,
				CardsLoaded: true,
				CardTitles: map[string]string{
					testCardA: "Единственная карточка \u202e" + testSecretToken,
				},
				SelectedCardID: testCardA,
				Metrics: &store.RequestMetricsReport{
					ProjectID: testProjID,
					RequestID: testDoneReqID,
					Window:    store.MetricsWindow{AsOf: asOf},
					Flow:      store.RequestFlow{State: "done"},
					Effort: store.RoleEffortSummary{
						// Coordinator has MUCH higher active time than card A; must never be attributed to card A!
						Coordinator: store.EffortMetric{WallClockActiveMS: ptrInt64(600_000), KnownDurationTurns: 2},
					},
					Cards: []store.RequestCardSummary{{
						CardID:                 testCardA,
						State:                  "done",
						StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(450), KnownCards: 1}, true),
						QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
						DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
						Quality:                store.CardQualityMetrics{ReviewSubmissions: 1, ReviewReturns: 0, ReworkReturns: 0},
						DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(12_000), TotalMS: ptrInt64(12_000)},
						Usage: store.UsageMetrics{
							ACPTurns:    1,
							TotalTokens: store.UsageCounter{Total: ptrInt64(0), ReportedTurns: 1, TotalTurns: 1},
						},
					}},
				},
			},
		})
		plain := strings.Join(RenderPlainLines(s, 120, 28, now), "\n")
		flat := strings.Join(strings.Fields(plain), " ")
		for _, want := range []string{
			"Координатор (запрос целиком, не входит в карточки): активно 10м 00с",
			"Макс. акт. время разраб.: Единственная карточка [СКРЫТО] — 12с",
			"Макс. токены разраб.: нет (у всех 0)",
			"Ожид. завис.: 0с · Очередь: 0с · Акт. разраб.: 12с · Ревью карточки: 450мс",
			"Возвраты: всего 0 (с ревью 0) · Токены разраб.: 0 (1/1 ход.)",
			"[макс. время]",
		} {
			if !strings.Contains(flat, want) {
				t.Fatalf("missing %q in single-card compare:\n%s", want, plain)
			}
		}
		if strings.Contains(flat, "[макс. токены]") {
			t.Fatalf("explicit 0 tokens must not get [макс. токены] leader badge:\n%s", plain)
		}

		rawANSI := Render(s, 120, 28, now)
		if strings.Contains(rawANSI, testSecretToken) {
			t.Fatal("owner secret leaked in card compare ANSI output")
		}
		if strings.Contains(rawANSI, "\x1b]0;HIJACK") || strings.ContainsRune(rawANSI, '\u202e') {
			t.Fatal("unsafe OSC/BiDi sequence leaked in card compare ANSI output")
		}

		narrow := RenderPlainLines(s, 58, 18, now)
		if len(narrow) != 18 {
			t.Fatalf("expected 18 lines on 58x18, got %d", len(narrow))
		}
		for i, l := range narrow {
			if DisplayWidth(l) > 58 {
				t.Fatalf("narrow line %d exceeded 58 cols (%d): %q", i, DisplayWidth(l), l)
			}
		}
	})

	t.Run("partial_unknown_unavailable_and_overflow", func(t *testing.T) {
		s := NewState("http://127.0.0.1:7331")
		s.HasSnapshot = true
		s.Status = StatusFresh
		s.Snapshot.FetchedAt = now
		s.Views = append(s.Views, ViewFrame{
			Kind: ViewCardCompare,
			CardCompare: &CardCompareDetail{
				RequestID:   testLiveReqID,
				ProjectName: "Бета",
				RequestGoal: "Частичные и неизвестные данные",
				Loaded:      true,
				CardsLoaded: true,
				CardTitles: map[string]string{
					testCardA: "Карточка А (частичная)",
					testCardB: "Карточка Б (неизв. и н/д)",
					testCardC: "Карточка В (0 ходов)",
				},
				SelectedCardID: testCardA,
				Metrics: &store.RequestMetricsReport{
					ProjectID: testProjID,
					RequestID: testLiveReqID,
					Window:    store.MetricsWindow{AsOf: asOf},
					Flow:      store.RequestFlow{State: "in_progress"},
					Cards: []store.RequestCardSummary{
						{
							CardID:                 testCardA,
							State:                  "development",
							StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(5_000), KnownCards: 1, UnknownCards: 1}, true),
							QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(3_000), KnownCards: 1},
							DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
							Quality:                store.CardQualityMetrics{ReviewSubmissions: 1, ReviewReturns: 1, ReworkReturns: 2},
							DeveloperEffort:        store.EffortMetric{ClaimedTurns: 2, OpenTurns: 1, KnownDurationTurns: 1, UnknownDurationTurns: 1, WallClockActiveMS: ptrInt64(40_000)},
							Usage:                  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(8200), ReportedTurns: 1, MissingTurns: 1, TotalTurns: 2}},
						},
						{
							CardID:                 testCardB,
							State:                  "unknown",
							DependsOn:              []string{testCardA},
							StageTime:              makeStageMap(store.StageTimeMetric{}, false), // missing "review" key -> н/д
							QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: nil, UnknownCards: 0},
							DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: nil, UnknownCards: 1},
							Quality:                store.CardQualityMetrics{},
							DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, UnknownDurationTurns: 1, WallClockActiveMS: nil},
							Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: nil, ReportedTurns: 0, MissingTurns: 1, TotalTurns: 1}},
						},
						{
							CardID:                 testCardC,
							State:                  "planned",
							StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(0)}, true),
							QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(1_500), KnownCards: 1},
							DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
							DeveloperEffort:        store.EffortMetric{WallClockActiveMS: ptrInt64(0)},
							Usage:                  store.UsageMetrics{ACPTurns: 0, TotalTokens: store.UsageCounter{TotalTurns: 0}},
						},
					},
				},
			},
		})
		plain := strings.Join(RenderPlainLines(s, 140, 36, now), "\n")
		flat := strings.Join(strings.Fields(plain), " ")
		for _, want := range []string{
			"Макс. акт. время разраб.: Карточка А (частичная) — 40с (по изв.; неполн./неизв. у 2 из 3 карт.) (есть акт. ход)",
			"Макс. токены разраб.: Карточка А (частичная) — 8200 (1/2 ход.) (по учтённым; неполн./неизв. у 2 из 3 карт.)",
			"[идёт] [макс. время*] [макс. токены*]",
			"Акт. разраб.: 40с (неполн., без 1 ход.) (откр.: 1) · Ревью карточки: 5с (неполн.)",
			"Возвраты: всего 2 (с ревью 1) · Токены разраб.: 8200 (неполн.: 1/2 ход.)",
			"Ожид. завис. (1): неизв. · Очередь: н/д · Акт. разраб.: неизв. (неизв. ход.: 1) · Ревью карточки: н/д",
			"Токены разраб.: неизв. (0/1 ход.)",
			"Токены разраб.: — (0 ход.)",
		} {
			if !strings.Contains(flat, want) {
				t.Fatalf("missing %q in partial/unknown/unavailable render:\n%s", want, plain)
			}
		}

		// Overflow card must block numeric token leader fabrication.
		s.Views[len(s.Views)-1].CardCompare.Metrics.Cards[1].Usage.TotalTokens = store.UsageCounter{
			Overflow: true, ReportedTurns: 2, TotalTurns: 2,
		}
		ovFlat := strings.Join(strings.Fields(strings.Join(RenderPlainLines(s, 140, 36, now), "\n")), " ")
		for _, want := range []string{
			"Макс. токены разраб.: переполн. у Карточка Б (неизв. и н/д) (точное сравнение невозможно)",
			"Токены разраб.: переполн. (учтено 2/2 ход.)",
		} {
			if !strings.Contains(ovFlat, want) {
				t.Fatalf("missing %q in overflow render:\n%s", want, ovFlat)
			}
		}
	})
}

// TestCardCompareNullOrMalformedCardsRejected protects against the visible
// failure where a response with "cards": null or a partial card object is
// accepted as an empty card list or synthesizes false zeros.
func TestCardCompareNullOrMalformedCardsRejected(t *testing.T) {
	asOf := time.Date(2026, 12, 16, 12, 5, 0, 0, time.UTC).Format(time.RFC3339Nano)
	var mode atomic.Int32 // 0 = cards:null, 1 = malformed card object

	srv := localtest.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/stats/requests/" + testDoneReqID:
			if mode.Load() == 0 {
				// Valid request metrics except Cards is nil -> JSON "cards": null
				_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
					ProjectID: testProjID, RequestID: testDoneReqID,
					Window: store.MetricsWindow{AsOf: asOf},
					Flow:   store.RequestFlow{State: "done"},
				})
				return
			}
			// Cards contains an incomplete object missing developer_effort/usage/quality
			_, _ = w.Write([]byte(`{
				"project_id":"` + testProjID + `",
				"request_id":"` + testDoneReqID + `",
				"window":{"as_of":"` + asOf + `","from":null,"to":null},
				"live":{"counts":{},"running":[],"queued":[],"waiting_for_owner":[],"blocked":[],"dependency_waiting":[]},
				"flow":{"state":"done"},
				"effort":{"total":{"claimed_turns":0,"overlapping_turns":0,"open_turns":0,"known_duration_turns":0,"unknown_duration_turns":0},"coordinator":{"claimed_turns":0,"overlapping_turns":0,"open_turns":0,"known_duration_turns":0,"unknown_duration_turns":0},"developer":{"claimed_turns":0,"overlapping_turns":0,"open_turns":0,"known_duration_turns":0,"unknown_duration_turns":0}},
				"waits":{"owner_decision_wait_ms":0,"blocked_ms":0,"combined_human_wait_ms":0,"overlap_ms":0,"unknown_block_intervals":0},
				"quality":{"review_submissions":0,"review_returns":0,"rework_returns":0,"completed_cards":0,"reviewed_completed_cards":0,"unreviewed_completed_cards":0,"first_pass_accepted_cards":0},
				"autonomy":{"owner_decisions_asked":0,"owner_decisions_answered":0,"owner_decisions_open_at_end":0,"owner_messages":0,"confirmed_operational_recoveries":0,"other_owner_contact_messages":0},
				"reliability":{"open_turns":0,"automatic_setup_retries":0,"automatic_setup_requeues":0},
				"usage":{"acp_turns":0,"total_tokens":{"overflow":false,"reported_turns":0,"missing_turns":0,"total_turns":0}},
				"cards":[{"card_id":"` + testCardA + `","state":"done"}]
			}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "next_after": 0})
		}
	}))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	for _, tc := range []struct {
		name string
		m    int32
	}{
		{"null_cards", 0},
		{"incomplete_card_entry", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode.Store(tc.m)
			cc := client.FetchCardCompare(t.Context(), testDoneReqID, "Альфа", "Проверка")
			if cc.hasUsableMetrics() || cc.MetricsCardsError == "" {
				t.Fatalf("expected invalid cards section rejected, got usable=%v err=%q cardsErr=%q",
					cc.hasUsableMetrics(), cc.MetricsError, cc.MetricsCardsError)
			}
			s := NewState(srv.URL)
			s.Views = append(s.Views, ViewFrame{Kind: ViewCardCompare, CardCompare: &cc})
			plain := strings.Join(RenderPlainLines(s, 120, 24, time.Now()), "\n")
			if strings.Contains(plain, "Карточек в запросе пока нет") {
				t.Fatalf("invalid cards section must never render as empty list:\n%s", plain)
			}
			if !strings.Contains(plain, "Не удалось загрузить агрегаты карточек") {
				t.Fatalf("expected explicit unavailable error on screen:\n%s", plain)
			}
		})
	}
}

// TestCardCompareSelectionScrollAndBackPreservation protects against the
// visible failure where refreshing card comparison resets the selected card ID
// or scroll offset, pressing Enter in Б1 opens a stub/fetch, or returning via
// Esc loses the parent report's scroll position.
func TestCardCompareSelectionScrollAndBackPreservation(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 10, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	makeCard := func(id string, activeMS, tok int64) store.RequestCardSummary {
		return store.RequestCardSummary{
			CardID:                 id,
			State:                  "done",
			StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(2_000), KnownCards: 1}, true),
			QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(1_000), KnownCards: 1},
			DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
			DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(activeMS)},
			Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(tok), ReportedTurns: 1, TotalTurns: 1}},
		}
	}

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind:   ViewRequestReport,
		Scroll: 4,
		Report: &RequestReportDetail{
			RequestID:   testLiveReqID,
			ProjectName: "Альфа",
			RequestGoal: "Много карточек",
			Loaded:      true,
			Metrics: &store.RequestMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow:      store.RequestFlow{State: "in_progress"},
				Cards: []store.RequestCardSummary{
					makeCard(testCardA, 10_000, 1000),
					makeCard(testCardB, 20_000, 2000),
					makeCard(testCardC, 30_000, 3000),
					makeCard(testCardD, 40_000, 4000),
				},
			},
		},
	})

	// Open card compare from ViewRequestReport via 'c'.
	act := s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 18)
	if act.Kind != ActionFetchDetail || act.View != ViewCardCompare || act.RequestID != testLiveReqID {
		t.Fatalf("expected 'c' to open ViewCardCompare, got %+v", act)
	}
	if s.CurrentView().CardCompare.SelectedCardID != testCardA {
		t.Fatalf("expected initial selection on first card %s, got %s", testCardA, s.CurrentView().CardCompare.SelectedCardID)
	}

	// Move down to card D and render at short height (18) so scroll advances.
	s.HandleKey(Key{Code: KeyDown}, 18)
	s.HandleKey(Key{Code: KeyDown}, 18)
	s.HandleKey(Key{Code: KeyDown}, 18)
	_ = RenderPlainLines(s, 100, 18, now)
	if s.CurrentView().CardCompare.SelectedCardID != testCardD {
		t.Fatalf("expected selection on card D, got %s", s.CurrentView().CardCompare.SelectedCardID)
	}
	scrollBeforeRefresh := s.CurrentView().Scroll
	if scrollBeforeRefresh == 0 {
		t.Fatalf("expected non-zero scroll to show card D at height 18")
	}

	assertCardCompareEnterHistoryRoundTrip(t, s, scrollBeforeRefresh)

	// Refresh with updated metrics and reordered/added cards: selection by CardID and scroll must remain intact!
	s.ApplyCardCompare(CardCompareDetail{
		RequestID:   testLiveReqID,
		ProjectName: "Альфа",
		Loaded:      true,
		CardsLoaded: true,
		CardTitles: map[string]string{
			testCardA: "Карта А",
			testCardB: "Карта Б",
			testCardC: "Карта В",
			testCardD: "Карта Г",
		},
		Metrics: &store.RequestMetricsReport{
			ProjectID: testProjID,
			RequestID: testLiveReqID,
			Window:    store.MetricsWindow{AsOf: asOf},
			Flow:      store.RequestFlow{State: "in_progress"},
			Cards: []store.RequestCardSummary{
				makeCard(testCardA, 15_000, 1500),
				makeCard(testCardD, 45_000, 4500), // moved index 3 -> 1
				makeCard(testCardB, 25_000, 2500),
				makeCard(testCardC, 35_000, 3500),
			},
		},
	})
	if s.CurrentView().CardCompare.SelectedCardID != testCardD {
		t.Fatalf("selection did not stay anchored on CardID %s after refresh: got %s", testCardD, s.CurrentView().CardCompare.SelectedCardID)
	}
	if s.CurrentView().Scroll != scrollBeforeRefresh {
		t.Fatalf("scroll jumped on refresh: got %d want %d", s.CurrentView().Scroll, scrollBeforeRefresh)
	}

	// Open help '?' and close with Esc: selection and scroll remain intact.
	s.HandleKey(Key{Code: KeyRune, Rune: '?'}, 18)
	if s.CurrentView().Kind != ViewHelp {
		t.Fatalf("expected ViewHelp, got %s", s.CurrentView().Kind)
	}
	helpPlain := strings.Join(RenderPlainLines(s, 110, 30, now), "\n")
	if !strings.Contains(helpPlain, "сравнение карточек") {
		t.Fatalf("help screen missing card comparison shortcut:\n%s", helpPlain)
	}
	s.HandleKey(Key{Code: KeyEsc}, 18)
	if s.CurrentView().Kind != ViewCardCompare || s.CurrentView().CardCompare.SelectedCardID != testCardD || s.CurrentView().Scroll != scrollBeforeRefresh {
		t.Fatalf("returning from help lost card compare state: view=%s sel=%s scroll=%d",
			s.CurrentView().Kind, s.CurrentView().CardCompare.SelectedCardID, s.CurrentView().Scroll)
	}

	// Esc returns to ViewRequestReport with its Scroll=4 preserved!
	backAct := s.HandleKey(Key{Code: KeyEsc}, 18)
	if backAct.Kind != ActionFetchDetail || backAct.View != ViewRequestReport {
		t.Fatalf("expected Esc to reveal ViewRequestReport with refresh action, got %+v", backAct)
	}
	if s.CurrentView().Kind != ViewRequestReport || s.CurrentView().Scroll != 4 {
		t.Fatalf("parent ViewRequestReport scroll lost: view=%s scroll=%d want 4", s.CurrentView().Kind, s.CurrentView().Scroll)
	}
}

func assertCardCompareEnterHistoryRoundTrip(t *testing.T, s *State, scrollBeforeRefresh int) {
	t.Helper()
	entAct := s.HandleKey(Key{Code: KeyEnter}, 18)
	if entAct.Kind != ActionFetchDetail || entAct.View != ViewCardHistory || entAct.RequestID != testLiveReqID || entAct.CardID != testCardD {
		t.Fatalf("Enter in ViewCardCompare must open ViewCardHistory for selected card: act=%+v view=%s", entAct, s.CurrentView().Kind)
	}
	if s.CurrentView().Kind != ViewCardHistory || s.CurrentView().CardHistory == nil || s.CurrentView().CardHistory.CardID != testCardD {
		t.Fatalf("expected ViewCardHistory for %s, got view=%s ch=%+v", testCardD, s.CurrentView().Kind, s.CurrentView().CardHistory)
	}
	backFromHist := s.HandleKey(Key{Code: KeyEsc}, 18)
	if backFromHist.Kind != ActionFetchDetail || backFromHist.View != ViewCardCompare || backFromHist.RequestID != testLiveReqID {
		t.Fatalf("expected Esc from ViewCardHistory to refresh ViewCardCompare, got %+v", backFromHist)
	}
	if s.CurrentView().Kind != ViewCardCompare || s.CurrentView().CardCompare.SelectedCardID != testCardD || s.CurrentView().Scroll != scrollBeforeRefresh {
		t.Fatalf("returning from ViewCardHistory lost selection or scroll: view=%s sel=%s scroll=%d want %d",
			s.CurrentView().Kind, s.CurrentView().CardCompare.SelectedCardID, s.CurrentView().Scroll, scrollBeforeRefresh)
	}
}

type cardCompareRunnerFixture struct {
	overviewHits       atomic.Int32
	openMetricsHits    atomic.Int32
	openCardsHits      atomic.Int32
	doneMetricsHits    atomic.Int32
	doneCardsHits      atomic.Int32
	forbiddenPerCard   atomic.Int32
	failOpenCards      atomic.Bool
	blockOpenMetricsCh chan struct{}
	openMetricsStarted chan struct{}
	openTurns          atomic.Int32
}

func (f *cardCompareRunnerFixture) serveLiveMetrics(w http.ResponseWriter, r *http.Request, asOf string) {
	f.openMetricsHits.Add(1)
	if f.blockOpenMetricsCh != nil {
		select {
		case f.openMetricsStarted <- struct{}{}:
		default:
		}
		select {
		case <-f.blockOpenMetricsCh:
		case <-r.Context().Done():
			return
		}
	}
	turns := int(f.openTurns.Load())
	_ = json.NewEncoder(w).Encode(store.RequestMetricsReport{
		ProjectID: testProjID, RequestID: testLiveReqID, Window: store.MetricsWindow{AsOf: asOf},
		Flow:   store.RequestFlow{State: "in_progress", OpenElapsedMS: ptrInt64(90_000)},
		Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: turns, KnownDurationTurns: turns, WallClockActiveMS: ptrInt64(55_000)}},
		Usage:  store.UsageMetrics{ACPTurns: turns, TotalTokens: store.UsageCounter{Total: ptrInt64(11000), ReportedTurns: turns, TotalTurns: turns}},
		Cards: []store.RequestCardSummary{
			{
				CardID: testCardA, State: "development",
				StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(5_000), KnownCards: 1}, true),
				QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(2_000), KnownCards: 1},
				DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
				DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(40_000)},
				Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(3000), ReportedTurns: 1, TotalTurns: 1}},
			},
			{
				CardID: testCardB, State: "review", DependsOn: []string{testCardA},
				StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(15_000), KnownCards: 1}, true),
				QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(3_000), KnownCards: 1},
				DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(12_000), KnownCards: 1},
				Quality:                store.CardQualityMetrics{ReviewSubmissions: 2, ReviewReturns: 1, ReworkReturns: 1},
				DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(15_000)},
				Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(8000), ReportedTurns: 1, TotalTurns: 1}},
			},
		},
	})
}

func (f *cardCompareRunnerFixture) handle(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+testSecretToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/stats/tasks/") || strings.Contains(r.URL.Path, "/transitions") {
		f.forbiddenPerCard.Add(1)
		http.Error(w, "forbidden per-card polling", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	asOf := time.Date(2026, 12, 16, 12, 20, int(f.overviewHits.Load()%50), 0, time.UTC).Format(time.RFC3339Nano)
	el := int64(90_000)

	switch r.URL.Path {
	case "/v1/overview":
		f.overviewHits.Add(1)
		_ = enc.Encode(store.OverviewReport{
			AsOf:     asOf,
			Projects: []store.OverviewProject{{ID: testProjID, Name: "Альфа", ReviewMode: domain.ReviewModeCoordinator, HasRequests: true, OpenCount: 1}},
			OpenRequests: []store.OverviewOpenRequest{{
				ID: testLiveReqID, ProjectID: testProjID, Goal: "Активный запрос", State: "in_progress",
				CreatedAt: "2026-12-16T12:18:00Z", ElapsedMS: &el, CardsTotal: 2,
				Usage: store.OverviewUsage{ACPTurns: int(f.openTurns.Load()), ActiveMS: &el},
			}},
			QueuedRequests: []store.OverviewOpenRequest{},
			DoneRequests: []store.OverviewDoneRequest{{
				ID: testDoneReqID, ProjectID: testProjID, Goal: "Завершённый запрос", State: "done", HasSummary: true, CreatedAt: "2026-12-16T11:00:00Z",
			}},
			OpenQuestions: []store.OverviewQuestion{},
			Blockers:      []store.OverviewBlocker{},
		})
	case "/acp/v1/requests/" + testLiveReqID:
		_ = enc.Encode(domain.Request{ID: testLiveReqID, ProjectID: testProjID, Goal: "Активный запрос", State: "in_progress"})
	case "/acp/v1/requests/" + testDoneReqID:
		_ = enc.Encode(domain.Request{ID: testDoneReqID, ProjectID: testProjID, Goal: "Завершённый запрос", State: "done", Result: &domain.RequestResult{Summary: "Готово"}})
	case "/acp/v1/requests/" + testLiveReqID + "/cards":
		f.openCardsHits.Add(1)
		if f.failOpenCards.Load() {
			http.Error(w, "cards unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = enc.Encode(map[string]any{
			"items": []domain.RequestCard{
				{ID: testCardA, RequestID: testLiveReqID, Title: "Движок А", State: "development"},
				{ID: testCardB, RequestID: testLiveReqID, Title: "Парсер Б", State: "review"},
			},
			"next_after": 0,
		})
	case "/acp/v1/requests/" + testDoneReqID + "/cards":
		f.doneCardsHits.Add(1)
		_ = enc.Encode(map[string]any{
			"items": []domain.RequestCard{
				{ID: testCardC, RequestID: testDoneReqID, Title: "Модуль В", State: "done"},
			},
			"next_after": 0,
		})
	case "/v1/stats/requests/" + testLiveReqID:
		f.serveLiveMetrics(w, r, asOf)
	case "/v1/stats/requests/" + testDoneReqID:
		f.doneMetricsHits.Add(1)
		_ = enc.Encode(store.RequestMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID, Window: store.MetricsWindow{AsOf: asOf},
			Flow:   store.RequestFlow{State: "done", LeadTimeMS: ptrInt64(60_000)},
			Effort: store.RoleEffortSummary{Total: store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(25_000)}},
			Usage:  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(4200), ReportedTurns: 1, TotalTurns: 1}},
			Cards: []store.RequestCardSummary{{
				CardID: testCardC, State: "done",
				StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(4_000), KnownCards: 1}, true),
				QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(1_000), KnownCards: 1},
				DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
				DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(25_000)},
				Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(4200), ReportedTurns: 1, TotalTurns: 1}},
			}},
		})
	case "/v1/stats/requests/" + testLiveReqID + "/reviews":
		_ = enc.Encode(store.RequestReviewsMetricsReport{
			ProjectID: testProjID, RequestID: testLiveReqID, RequestState: "in_progress",
			Window: store.MetricsWindow{AsOf: asOf},
			Rounds: []store.RequestReviewRoundMetrics{},
			ACP:    store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{}},
		})
	case "/v1/stats/requests/" + testDoneReqID + "/reviews":
		_ = enc.Encode(store.RequestReviewsMetricsReport{
			ProjectID: testProjID, RequestID: testDoneReqID, RequestState: "done",
			Window: store.MetricsWindow{AsOf: asOf},
			Rounds: []store.RequestReviewRoundMetrics{},
			ACP:    store.RequestReviewACPSummary{Intervals: []store.RequestReviewACPInterval{}},
		})
	case "/acp/v1/events":
		_ = enc.Encode(map[string]any{"instance_id": testInstID, "items": []any{}, "next_after": 0, "has_more": false})
	default:
		_ = enc.Encode(map[string]any{"items": []any{}, "next_after": 0})
	}
}

// TestRunnerCardCompareIsolationRetryCapAndSettledCache protects against:
//  1. Background per-card polling (/stats/tasks or /transitions) while viewing card comparison.
//  2. /cards 503 hiding numeric metrics or exceeding the 3-attempt retry cap.
//  3. Live polling continuing while hidden behind '?' help.
//  4. Settled done card comparison re-fetching on ticks or reopens instead of reusing caches.
func TestRunnerCardCompareIsolationRetryCapAndSettledCache(t *testing.T) {
	fx := &cardCompareRunnerFixture{}
	fx.openTurns.Store(2)
	fx.failOpenCards.Store(true)

	srv := localtest.NewServer(t, http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 120, h: 32}
	keys := make(chan Key, 32)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, client, screen, keys, resize, RunConfig{
			RefreshInterval:    15 * time.Millisecond,
			MetricsRetryDelay:  15 * time.Millisecond,
			ReportLiveInterval: 45 * time.Millisecond,
		})
	}()
	diag := func() string { return screen.LastFrame() }

	// Open ViewRequest -> ViewRequestReport -> ViewCardCompare while /cards fails with 503.
	waitUntilCond(t, "overview loaded", func() bool {
		return strings.Contains(screen.LastFrame(), "> [Альфа] Активный запрос")
	}, diag)
	keys <- Key{Code: KeyEnter}
	waitUntilCond(t, "ViewRequest loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ДЕТАЛИ ЗАПРОСА") && strings.Contains(f, "Активный запрос")
	}, diag)
	keys <- Key{Code: KeyRune, Rune: 't'}
	waitUntilCond(t, "ViewRequestReport loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") && strings.Contains(f, "Токены ACP: 11000")
	}, diag)

	cardsBeforeCompare := fx.openCardsHits.Load()
	metricsBeforeCompare := fx.openMetricsHits.Load()
	keys <- Key{Code: KeyRune, Rune: 'c'}

	// Numeric card comparison must render with fallback ShortIDs while /cards retries cap at 3.
	waitUntilCond(t, "card compare rendered + /cards retry cap reached", func() bool {
		f := screen.LastFrame()
		return fx.openCardsHits.Load() == cardsBeforeCompare+maxAutoMetricsRetries &&
			strings.Contains(f, "СРАВНЕНИЕ КАРТОЧЕК") &&
			strings.Contains(f, "карточка "+ShortID(testCardA)) &&
			strings.Contains(f, "карточка "+ShortID(testCardB)) &&
			strings.Contains(f, "Не удалось загрузить названия карточек")
	}, diag)

	// Wait past hypothetical 4th backoff window (15ms * 9 = 135ms) and verify live metrics
	// kept polling while /cards stayed strictly capped at 3 attempts.
	capDeadline := time.Now().Add(180 * time.Millisecond)
	waitUntilCond(t, "past backoff window with live metrics still ticking", func() bool {
		return time.Now().After(capDeadline) && fx.openMetricsHits.Load() >= metricsBeforeCompare+3
	}, diag)
	if got := fx.openCardsHits.Load() - cardsBeforeCompare; got != maxAutoMetricsRetries {
		t.Fatalf("/cards auto-retries exceeded cap %d: got %d", maxAutoMetricsRetries, got)
	}

	// Manual 'r' recovers card titles immediately and keeps selection on card B after moving down.
	keys <- Key{Code: KeyDown}
	fx.failOpenCards.Store(false)
	keys <- Key{Code: KeyRune, Rune: 'r'}
	waitUntilCond(t, "manual r recovered card titles and kept selection on card B", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "Движок А") &&
			strings.Contains(f, "> 2. [ревью] Парсер Б") &&
			!strings.Contains(f, "Не удалось загрузить названия карточек")
	}, diag)

	// Hide behind ViewHelp ('?'): live polling must pause.
	keys <- Key{Code: KeyRune, Rune: '?'}
	waitUntilCond(t, "help opened", func() bool { return strings.Contains(screen.LastFrame(), "СПРАВКА ПО УПРАВЛЕНИЮ") }, diag)
	metricsWhileHidden := fx.openMetricsHits.Load()
	baseOv := fx.overviewHits.Load()
	waitUntilCond(t, "overview ticks while hidden behind help", func() bool { return fx.overviewHits.Load() >= baseOv+5 }, diag)
	if fx.openMetricsHits.Load() != metricsWhileHidden {
		t.Fatalf("live card compare polled while hidden behind help: got %d want %d", fx.openMetricsHits.Load(), metricsWhileHidden)
	}
	keys <- Key{Code: KeyEsc} // close help

	// Return to ViewMain, open settled done request -> ViewRequestReport -> ViewCardCompare.
	verifySettledDoneCardCompareCache(t, fx, screen, keys, diag)

	if fx.forbiddenPerCard.Load() != 0 {
		t.Fatalf("card comparison polled forbidden per-card endpoints %d times", fx.forbiddenPerCard.Load())
	}

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func verifySettledDoneCardCompareCache(t *testing.T, fx *cardCompareRunnerFixture, screen *recordingScreen, keys chan<- Key, diag func() string) {
	t.Helper()
	keys <- Key{Code: KeyEsc} // -> ViewRequestReport
	keys <- Key{Code: KeyEsc} // -> ViewRequest
	keys <- Key{Code: KeyEsc} // -> ViewMain
	waitUntilCond(t, "back to ViewMain", func() bool { return strings.Contains(screen.LastFrame(), "ЗАВЕРШЁННЫЕ (1)") }, diag)
	keys <- Key{Code: KeyRune, Rune: 'c'}
	keys <- Key{Code: KeyRune, Rune: 'G'}
	keys <- Key{Code: KeyEnter} // ViewRequest (done)
	waitUntilCond(t, "done ViewRequest loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ДЕТАЛИ ЗАПРОСА") &&
			strings.Contains(f, "Завершённый запрос") &&
			strings.Contains(f, "Модуль В")
	}, diag)
	keys <- Key{Code: KeyEnter} // ViewRequestReport (done)
	waitUntilCond(t, "done ViewRequestReport loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") &&
			strings.Contains(f, "Токены ACP: 4200") &&
			strings.Contains(f, "Внешнее ревью:")
	}, diag)

	doneMetricsAfterReport := fx.doneMetricsHits.Load()
	doneCardsBeforeCompare := fx.doneCardsHits.Load()
	keys <- Key{Code: KeyEnter} // Enter on ViewRequestReport opens ViewCardCompare!
	waitUntilCond(t, "done ViewCardCompare loaded", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "СРАВНЕНИЕ КАРТОЧЕК") &&
			strings.Contains(f, "Модуль В") &&
			fx.doneCardsHits.Load() >= doneCardsBeforeCompare+1
	}, diag)

	// Settled done report cache should have served stats request with 0 extra HTTP hits!
	if fx.doneMetricsHits.Load() != doneMetricsAfterReport {
		t.Fatalf("settled done card compare bypassed doneReportCache for stats request: got %d want %d",
			fx.doneMetricsHits.Load(), doneMetricsAfterReport)
	}
	doneCardsAfterFirstOpen := fx.doneCardsHits.Load()
	baseOv := fx.overviewHits.Load()
	waitUntilCond(t, "4+ ticks on settled done card compare", func() bool { return fx.overviewHits.Load() >= baseOv+4 }, diag)
	if fx.doneMetricsHits.Load() != doneMetricsAfterReport || fx.doneCardsHits.Load() != doneCardsAfterFirstOpen {
		t.Fatalf("settled done card compare polled automatically: metrics=%d/%d cards=%d/%d",
			fx.doneMetricsHits.Load(), doneMetricsAfterReport, fx.doneCardsHits.Load(), doneCardsAfterFirstOpen)
	}

	// Reopen done ViewCardCompare: must hit doneCardCompareCache (0 extra /cards and stats request hits!).
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "returned to done report", func() bool { return strings.Contains(screen.LastFrame(), "ВРЕМЯ И РЕВЬЮ") }, diag)
	keys <- Key{Code: KeyRune, Rune: 'c'}
	waitUntilCond(t, "reopened cached done card compare", func() bool {
		return strings.Contains(screen.LastFrame(), "СРАВНЕНИЕ КАРТОЧЕК") && strings.Contains(screen.LastFrame(), "Модуль В")
	}, diag)
	if fx.doneCardsHits.Load() != doneCardsAfterFirstOpen || fx.doneMetricsHits.Load() != doneMetricsAfterReport {
		t.Fatalf("reopened settled done card compare bypassed cache: cards=%d/%d metrics=%d/%d",
			fx.doneCardsHits.Load(), doneCardsAfterFirstOpen, fx.doneMetricsHits.Load(), doneMetricsAfterReport)
	}
}

// TestCardCompareStaleResponseDroppedAfterEsc protects against the visible
// failure where a delayed CardCompare HTTP response arriving after the user
// pressed Esc back to ViewRequestReport (or switched to another request)
// corrupts the active screen.
func TestCardCompareStaleResponseDroppedAfterEsc(t *testing.T) {
	s := NewState("http://127.0.0.1:7331")
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardCompare,
		CardCompare: &CardCompareDetail{
			RequestID:      testLiveReqID,
			Loaded:         true,
			SelectedCardID: testCardA,
		},
	})
	// Applying a response belonging to a DIFFERENT request ID must be ignored.
	s.ApplyCardCompare(CardCompareDetail{
		RequestID:   testDoneReqID,
		ProjectName: "Чужой",
		Loaded:      true,
	})
	if s.CurrentView().CardCompare.ProjectName == "Чужой" {
		t.Fatal("ApplyCardCompare applied response from a different request ID")
	}

	// Runner-level sequence guard: slow cardCompare fetch canceled & dropped when user leaves screen.
	fx := &cardCompareRunnerFixture{
		blockOpenMetricsCh: make(chan struct{}),
		openMetricsStarted: make(chan struct{}, 4),
	}
	fx.openTurns.Store(1)
	srv := localtest.NewServer(t, http.HandlerFunc(fx.handle))
	defer srv.Close()

	client, err := NewClient(localtest.Daemon(t, srv.URL), testSecretToken)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	screen := &recordingScreen{w: 120, h: 30}
	keys := make(chan Key, 16)
	resize := make(chan os.Signal, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- Run(ctx, client, screen, keys, resize, RunConfig{RefreshInterval: 50 * time.Millisecond})
	}()
	diag := func() string { return screen.LastFrame() }

	waitUntilCond(t, "overview loaded", func() bool {
		return strings.Contains(screen.LastFrame(), "> [Альфа] Активный запрос")
	}, diag)
	keys <- Key{Code: KeyEnter} // ViewRequest (starts slow metrics read)
	select {
	case <-fx.openMetricsStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow metrics start")
	}
	keys <- Key{Code: KeyRune, Rune: 't'} // ViewRequestReport
	keys <- Key{Code: KeyRune, Rune: 'c'} // ViewCardCompare (in-flight slow stats request)
	waitUntilCond(t, "on card compare", func() bool { return strings.Contains(screen.LastFrame(), "СРАВНЕНИЕ КАРТОЧЕК") }, diag)

	// Immediately Esc back to ViewRequestReport while slow cardCompare request is still blocked,
	// then unblock the server and verify ViewRequestReport stays active (stale cardCompare never wins).
	keys <- Key{Code: KeyEsc}
	waitUntilCond(t, "back to ViewRequestReport", func() bool { return strings.Contains(screen.LastFrame(), "ВРЕМЯ И РЕВЬЮ") }, diag)
	close(fx.blockOpenMetricsCh)
	waitUntilCond(t, "ViewRequestReport loaded after unblock", func() bool {
		f := screen.LastFrame()
		return strings.Contains(f, "ВРЕМЯ И РЕВЬЮ") && strings.Contains(f, "Токены ACP: 11000")
	}, diag)

	keys <- Key{Code: KeyRune, Rune: 'q'}
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func makeTallCompareCardsFixture(asOf string) (*store.RequestMetricsReport, map[string]string) {
	longTitleA := "Первая длинная карточка " + strings.Repeat("альфа ", 120)
	longTitleB := "Вторая длинная карточка " + strings.Repeat("бета ", 140)
	metrics := &store.RequestMetricsReport{
		ProjectID: testProjID,
		RequestID: testLiveReqID,
		Window:    store.MetricsWindow{AsOf: asOf},
		Flow:      store.RequestFlow{State: "in_progress"},
		Cards: []store.RequestCardSummary{
			{
				CardID:                 testCardA,
				State:                  "development",
				StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(9_000), KnownCards: 1}, true),
				QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(2_000), KnownCards: 1},
				DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(0), KnownCards: 1},
				Quality:                store.CardQualityMetrics{ReviewSubmissions: 2, ReviewReturns: 1, ReworkReturns: 2},
				DeveloperEffort:        store.EffortMetric{ClaimedTurns: 2, KnownDurationTurns: 2, WallClockActiveMS: ptrInt64(41_000)},
				Usage:                  store.UsageMetrics{ACPTurns: 2, TotalTokens: store.UsageCounter{Total: ptrInt64(7321), ReportedTurns: 2, TotalTurns: 2}},
			},
			{
				CardID:                 testCardB,
				State:                  "review",
				DependsOn:              []string{testCardA},
				StageTime:              makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(14_000), KnownCards: 1}, true),
				QueueTimeInPeriod:      store.StageTimeMetric{TotalMS: ptrInt64(3_000), KnownCards: 1},
				DependencyWaitInPeriod: store.StageTimeMetric{TotalMS: ptrInt64(12_000), KnownCards: 1},
				Quality:                store.CardQualityMetrics{ReviewSubmissions: 1, ReviewReturns: 0, ReworkReturns: 0},
				DeveloperEffort:        store.EffortMetric{ClaimedTurns: 1, KnownDurationTurns: 1, WallClockActiveMS: ptrInt64(18_000)},
				Usage:                  store.UsageMetrics{ACPTurns: 1, TotalTokens: store.UsageCounter{Total: ptrInt64(9876), ReportedTurns: 1, TotalTurns: 1}},
			},
		},
	}
	return metrics, map[string]string{testCardA: longTitleA, testCardB: longTitleB}
}

func renderCardCompare40x12(t *testing.T, s *State, now time.Time) string {
	t.Helper()
	lines := RenderPlainLines(s, 40, 12, now)
	if len(lines) != 12 {
		t.Fatalf("expected 12 lines at 40x12, got %d", len(lines))
	}
	for i, l := range lines {
		if DisplayWidth(l) > 40 {
			t.Fatalf("40x12 line %d exceeded 40 cols (%d): %q", i, DisplayWidth(l), l)
		}
	}
	return strings.Join(strings.Fields(strings.Join(lines, "\n")), " ")
}

func scrollToTallCardAMetrics(t *testing.T, s *State, now time.Time) int {
	t.Helper()
	var sawTime, sawReview, sawReturns, sawTokens bool
	for step := 0; step < 40 && s.CurrentView().CardCompare.SelectedCardID == testCardA; step++ {
		if step%2 == 0 {
			s.HandleKey(Key{Code: KeyPageDown}, 12)
		} else {
			s.HandleKey(Key{Code: KeyDown}, 12)
		}
		flat := renderCardCompare40x12(t, s, now)
		if s.CurrentView().CardCompare.SelectedCardID != testCardA {
			break
		}
		sawTime = sawTime || strings.Contains(flat, "Акт. разраб.: 41с")
		sawReview = sawReview || strings.Contains(flat, "Ревью карточки: 9с")
		sawReturns = sawReturns || strings.Contains(flat, "Возвраты: всего 2 (с ревью 1)")
		if strings.Contains(flat, "Токены разраб.: 7321 (2/2 ход.)") {
			sawTokens = true
			break
		}
	}
	if !sawTime || !sawReview || !sawReturns || !sawTokens {
		t.Fatalf("Card A metrics unreachable by keyboard on 40x12: time=%v review=%v returns=%v tokens=%v",
			sawTime, sawReview, sawReturns, sawTokens)
	}
	return s.CurrentView().Scroll
}

// TestCardCompareTallCardsNarrow40x12ReachableAndHistoryReturn protects against
// the visible failure (adversarial-1) where two cards with ~700-char titles on
// a 40x12 terminal each exceed bodyHeight and Down/PgDn/Up jump directly between
// card headers, leaving the first card's active time, review time, returns, and
// tokens unreachable by keyboard. It also verifies returning from card history
// and refreshing preserve SelectedCardID and Scroll.
func TestCardCompareTallCardsNarrow40x12ReachableAndHistoryReturn(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 50, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)
	metrics, titles := makeTallCompareCardsFixture(asOf)

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardCompare,
		CardCompare: &CardCompareDetail{
			RequestID:      testLiveReqID,
			ProjectName:    "Альфа",
			RequestGoal:    "Высокие карточки на узком экране",
			Loaded:         true,
			CardsLoaded:    true,
			CardTitles:     titles,
			SelectedCardID: testCardA,
			Metrics:        cloneMetricsReport(metrics),
		},
	})

	_ = renderCardCompare40x12(t, s, now)
	cardAMetricsScroll := scrollToTallCardAMetrics(t, s, now)

	// Open Card A history right from the scrolled position and return via Esc:
	// SelectedCardID and Scroll must remain intact.
	act := s.HandleKey(Key{Code: KeyEnter}, 12)
	if act.Kind != ActionFetchDetail || act.View != ViewCardHistory || act.CardID != testCardA {
		t.Fatalf("expected Enter to open Card A history, got %+v", act)
	}
	s.HandleKey(Key{Code: KeyEsc}, 12)
	if s.CurrentView().Kind != ViewCardCompare || s.CurrentView().CardCompare.SelectedCardID != testCardA || s.CurrentView().Scroll != cardAMetricsScroll {
		t.Fatalf("Esc from history lost tall card selection/scroll: view=%s sel=%s scroll=%d want %d",
			s.CurrentView().Kind, s.CurrentView().CardCompare.SelectedCardID, s.CurrentView().Scroll, cardAMetricsScroll)
	}

	// Refresh with updated metrics and swapped card order: selection by CardID and scroll stay preserved.
	swapped := cloneMetricsReport(metrics)
	swapped.Cards[0], swapped.Cards[1] = swapped.Cards[1], swapped.Cards[0]
	s.ApplyCardCompare(CardCompareDetail{
		RequestID:   testLiveReqID,
		ProjectName: "Альфа",
		Loaded:      true,
		CardsLoaded: true,
		CardTitles:  titles,
		Metrics:     swapped,
	})
	if s.CurrentView().CardCompare.SelectedCardID != testCardA || s.CurrentView().Scroll != cardAMetricsScroll {
		t.Fatalf("refresh lost CardID selection or scroll: sel=%s scroll=%d want %d",
			s.CurrentView().CardCompare.SelectedCardID, s.CurrentView().Scroll, cardAMetricsScroll)
	}

	// Restore original order, scroll to Card B and reach Card B's tokens, then scroll back up to Card A.
	s.ApplyCardCompare(CardCompareDetail{
		RequestID:   testLiveReqID,
		ProjectName: "Альфа",
		Loaded:      true,
		CardsLoaded: true,
		CardTitles:  titles,
		Metrics:     cloneMetricsReport(metrics),
	})
	_ = renderCardCompare40x12(t, s, now)
	var sawCardBTokens bool
	for step := 0; step < 50; step++ {
		s.HandleKey(Key{Code: KeyPageDown}, 12)
		flat := renderCardCompare40x12(t, s, now)
		if s.CurrentView().CardCompare.SelectedCardID == testCardB && strings.Contains(flat, "Токены разраб.: 9876 (1/1 ход.)") {
			sawCardBTokens = true
			break
		}
	}
	if !sawCardBTokens {
		t.Fatalf("Card B tokens unreachable on 40x12:\n%s", strings.Join(RenderPlainLines(s, 40, 12, now), "\n"))
	}
	for step := 0; step < 50 && s.CurrentView().CardCompare.SelectedCardID != testCardA; step++ {
		s.HandleKey(Key{Code: KeyPageUp}, 12)
		_ = renderCardCompare40x12(t, s, now)
	}
	if s.CurrentView().CardCompare.SelectedCardID != testCardA {
		t.Fatalf("PgUp failed to return from tall Card B to Card A, got %s", s.CurrentView().CardCompare.SelectedCardID)
	}
}

// TestDetailViewsEndGAndNarrowHelpScrolling protects against two visible
// failures:
//  1. Pressing End or G on a long card history (>200 transitions) stops after
//     pageHeight*4 lines instead of reaching the last transition (bugs+impl-3).
//  2. Opening '?' help on a 40x12 terminal truncates the help screen with no
//     way to scroll to bottom shortcuts (adversarial-5).
func TestDetailViewsEndGAndNarrowHelpScrolling(t *testing.T) {
	now := time.Date(2026, 12, 16, 14, 55, 0, 0, time.UTC)
	asOf := now.Format(time.RFC3339Nano)

	// 1. Long card history (>200 transitions): End / G must jump straight to the last transition.
	transitions := make([]domain.CardTransition, 0, 220)
	for i := range 220 {
		from, to := "development", "review"
		if i%2 == 1 {
			from, to = "review", "development"
		}
		transitions = append(transitions, domain.CardTransition{
			RequestID: testLiveReqID,
			CardID:    testCardA,
			From:      from,
			To:        to,
			Version:   int64(i + 2),
			Author:    domain.Coordinator,
			Reason:    "шаг истории",
			CreatedAt: now.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
		})
	}
	transitions[len(transitions)-1].Reason = "ФИНАЛЬНЫЙ_МАРКЕР_220"

	s := NewState("http://127.0.0.1:7331")
	s.HasSnapshot = true
	s.Status = StatusFresh
	s.Snapshot.FetchedAt = now
	s.Views = append(s.Views, ViewFrame{
		Kind: ViewCardHistory,
		CardHistory: &CardHistoryDetail{
			RequestID:         testLiveReqID,
			CardID:            testCardA,
			CardTitle:         "Длинная история",
			ProjectName:       "Альфа",
			Loaded:            true,
			TransitionsLoaded: true,
			Transitions:       transitions,
			TaskMetrics: &store.CardMetricsReport{
				ProjectID: testProjID,
				RequestID: testLiveReqID,
				CardID:    testCardA,
				Window:    store.MetricsWindow{AsOf: asOf},
				Flow: store.CardFlow{
					State:     "development",
					StageTime: makeStageMap(store.StageTimeMetric{TotalMS: ptrInt64(10_000), KnownCards: 1}, true),
				},
			},
		},
	})

	_ = RenderPlainLines(s, 100, 16, now)
	s.HandleKey(Key{Code: KeyEnd}, 16)
	endFrame := strings.Join(RenderPlainLines(s, 100, 16, now), "\n")
	if !strings.Contains(endFrame, "ФИНАЛЬНЫЙ_МАРКЕР_220") {
		t.Fatalf("End key failed to reach the end of 220-transition card history:\n%s", endFrame)
	}
	s.HandleKey(Key{Code: KeyRune, Rune: 'g'}, 16)
	topFrame := strings.Join(RenderPlainLines(s, 100, 16, now), "\n")
	if !strings.Contains(topFrame, "ИСТОРИЯ КАРТОЧКИ") {
		t.Fatalf("g key failed to return to top of card history:\n%s", topFrame)
	}
	s.HandleKey(Key{Code: KeyRune, Rune: 'G'}, 16)
	gEndFrame := strings.Join(RenderPlainLines(s, 100, 16, now), "\n")
	if !strings.Contains(gEndFrame, "ФИНАЛЬНЫЙ_МАРКЕР_220") {
		t.Fatalf("G key failed to reach the end of 220-transition card history:\n%s", gEndFrame)
	}

	// 2. Help screen on narrow/short 40x12 terminal must scroll down to bottom lines and close cleanly.
	s.HandleKey(Key{Code: KeyRune, Rune: '?'}, 12)
	if s.CurrentView().Kind != ViewHelp {
		t.Fatalf("expected ViewHelp, got %s", s.CurrentView().Kind)
	}
	helpTop := strings.Join(RenderPlainLines(s, 40, 12, now), "\n")
	if strings.Contains(helpTop, "artelctl") {
		t.Fatalf("test assumption violated: 40x12 help already showed bottom line without scroll:\n%s", helpTop)
	}
	s.HandleKey(Key{Code: KeyEnd}, 12)
	helpBottomLines := RenderPlainLines(s, 40, 12, now)
	for i, l := range helpBottomLines {
		if DisplayWidth(l) > 40 {
			t.Fatalf("40x12 help line %d exceeded 40 cols (%d): %q", i, DisplayWidth(l), l)
		}
	}
	helpBottom := strings.Join(strings.Fields(strings.Join(helpBottomLines, "\n")), " ")
	if !strings.Contains(helpBottom, "artelctl") {
		t.Fatalf("End on 40x12 ViewHelp did not reveal bottom help text:\n%s", strings.Join(helpBottomLines, "\n"))
	}
	s.HandleKey(Key{Code: KeyHome}, 12)
	helpBackTop := strings.Join(RenderPlainLines(s, 40, 12, now), "\n")
	if !strings.Contains(helpBackTop, "СПРАВКА ПО УПРАВЛЕНИЮ") {
		t.Fatalf("Home on ViewHelp did not return to top:\n%s", helpBackTop)
	}
	s.HandleKey(Key{Code: KeyEsc}, 12)
	if s.CurrentView().Kind != ViewCardHistory {
		t.Fatalf("Esc did not close ViewHelp back to ViewCardHistory: got %s", s.CurrentView().Kind)
	}
}
