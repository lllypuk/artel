package tui

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

// TestSanitizeAndWrap protects against terminal escape injection (CSI/OSC/DCS/
// stray ESC/BiDi) and row-width overflow on Cyrillic and long unbreakable tokens.
func TestSanitizeAndWrap(t *testing.T) {
	malicious := "Цель \x1b]0;hijack\x07\x1b[31mкрасный\x1b[0m\x1bP123\x1b\\\u202eскрыто\x00\x1b["
	inline := SanitizeInline(malicious)
	if strings.ContainsRune(inline, 0x1b) || strings.ContainsRune(inline, 0x07) || strings.ContainsRune(inline, 0x00) || strings.ContainsRune(inline, 0x202e) {
		t.Fatalf("unsafe control sequence remained in inline text: %q", inline)
	}
	if !strings.Contains(inline, "Цель") || !strings.Contains(inline, "красный") || !strings.Contains(inline, "скрыто") {
		t.Fatalf("expected readable text preserved, got: %q", inline)
	}

	multi := SanitizeMultiline("Строка 1\r\n\x1b[2JСтрока 2\tколонка\x1b]52;c;abc\x07")
	if strings.ContainsRune(multi, 0x1b) || strings.ContainsRune(multi, '\r') {
		t.Fatalf("unsafe control remained in multiline text: %q", multi)
	}
	if !strings.Contains(multi, "Строка 1\nСтрока 2  колонка") {
		t.Fatalf("unexpected multiline output: %q", multi)
	}

	longSHA := "Коммит 0123456789abcdef0123456789abcdef01234567 проверен"
	wrapped := WrapText(longSHA, 24)
	if len(wrapped) < 3 {
		t.Fatalf("expected hard-wrapped long token, got %v", wrapped)
	}
	for _, line := range wrapped {
		if DisplayWidth(line) > 24 {
			t.Fatalf("wrapped line exceeded width 24 (%d): %q", DisplayWidth(line), line)
		}
	}
}

func makeSampleSnapshot() OverviewSnapshot {
	elDev := int64(95_000)
	elWait := int64(180_000)
	elBlock := int64(45_000)
	tok := int64(14200)
	outcome := "failed_start"
	failKind := "setup_error"
	return OverviewSnapshot{
		FetchedAt: time.Date(2026, 12, 15, 23, 50, 0, 0, time.UTC),
		Projects: []ProjectOverview{
			{ID: "p1", Name: "Альфа", ActiveCount: 1, QueuedCount: 1, DoneCount: 1},
			{ID: "p2", Name: "Бета", ActiveCount: 1, QuestionCount: 1, BlockerCount: 1},
			{ID: "p3", Name: "Гамма", Empty: true},
		},
		Attention: []AttentionItem{
			{
				Key:             "attn:question:d1",
				Kind:            AttentionQuestion,
				ProjectID:       "p2",
				ProjectName:     "Бета",
				RequestID:       "r2",
				RequestGoal:     "Настроить политику ревью",
				DecisionID:      "d1",
				Author:          "коорд",
				QuestionPreview: "Какой режим выбрать?",
				ElapsedMS:       &elWait,
			},
			{
				Key:         "attn:blocker:r2:coordinator",
				Kind:        AttentionBlocker,
				ProjectID:   "p2",
				ProjectName: "Бета",
				RequestID:   "r2",
				RequestGoal: "Настроить политику ревью",
				Participant: "coordinator",
				Role:        "коорд",
				BlockerKind: "ошибка подготовки адаптера",
				Blocker:     &store.LiveBlocker{Kind: "setup_failure", Outcome: &outcome, FailureKind: &failKind},
				ElapsedMS:   &elBlock,
			},
		},
		ActiveRequests: []RequestRow{
			{
				Key:           "req:r2",
				ProjectID:     "p2",
				ProjectName:   "Бета",
				RequestID:     "r2",
				Goal:          "Настроить политику ревью",
				State:         "in_progress",
				DisplayState:  "Ждёт ответа",
				CurrentTask:   "Координатор",
				AgentLabel:    "коорд · codex/gpt-6.2-astra",
				ElapsedMS:     &elWait,
				OpenQuestions: 1,
			},
			{
				Key:          "req:r1",
				ProjectID:    "p1",
				ProjectName:  "Альфа",
				RequestID:    "r1",
				Goal:         "Реализовать парсер",
				State:        "in_progress",
				DisplayState: "В работе",
				CurrentTask:  "Парсер (разработка)",
				AgentLabel:   "разраб · agy/gemini-pro",
				ElapsedMS:    &elDev,
				TokensTotal:  &tok,
				TokensKnown:  true,
			},
		},
		QueuedRequests: []RequestRow{
			{
				Key:          "req:r3",
				ProjectID:    "p1",
				ProjectName:  "Альфа",
				RequestID:    "r3",
				Goal:         "Очередная задача",
				State:        "todo",
				DisplayState: "В очереди",
			},
		},
		DoneRequests: []RequestRow{
			{
				Key:            "req:r4",
				ProjectID:      "p1",
				ProjectName:    "Альфа",
				RequestID:      "r4",
				Goal:           "Завершённая задача",
				State:          "done",
				DisplayState:   "Завершён",
				HasSummary:     true,
				SummaryPreview: "Всё проверено",
			},
		},
		TotalQuestions: 1,
		TotalBlockers:  1,
	}
}

// TestStateNavigationAndStableSelection verifies that:
// 1. Completed requests stay collapsed by default and toggle cleanly via 'c'.
// 2. Navigating Attention -> Question -> Request -> Esc -> Esc preserves selection context.
// 3. Removing an Attention item above a selected feed row keeps the cursor pinned on that exact request.
func TestStateNavigationAndStableSelection(t *testing.T) {
	s := NewState("http://127.0.0.1:7331")
	snap := makeSampleSnapshot()
	s.ApplySnapshot(snap, nil)

	if s.DoneExpanded {
		t.Fatal("completed requests must be collapsed by default")
	}
	if s.SelectedKey != "attn:question:d1" {
		t.Fatalf("expected initial selection on first attention item, got %q", s.SelectedKey)
	}

	// Open question detail -> jump to linked request -> return twice.
	act := s.HandleKey(Key{Code: KeyEnter}, 24)
	if act.Kind != ActionFetchDetail || act.View != ViewAttention || act.Attention == nil || act.Attention.DecisionID != "d1" {
		t.Fatalf("expected ActionFetchDetail for ViewAttention, got %+v", act)
	}
	s.ApplyAttentionDetail(AttentionDetail{
		Item:   snap.Attention[0],
		Loaded: true,
		Decision: &domain.RequestDecision{
			ID:             "d1",
			RequestID:      "r2",
			Question:       "Какой режим выбрать?",
			Scope:          "Режим ревью",
			Options:        []string{"Только координатор", "Обязательный revmux"},
			Recommendation: "Обязательный revmux",
		},
	})
	act2 := s.HandleKey(Key{Code: KeyEnter}, 24)
	if act2.Kind != ActionFetchDetail || act2.View != ViewRequest || act2.RequestID != "r2" {
		t.Fatalf("expected jump to ViewRequest r2, got %+v", act2)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	if s.CurrentView().Kind != ViewAttention {
		t.Fatalf("expected return to ViewAttention, got %s", s.CurrentView().Kind)
	}
	s.HandleKey(Key{Code: KeyEsc}, 24)
	if s.CurrentView().Kind != ViewMain || s.SelectedKey != "attn:question:d1" {
		t.Fatalf("expected return to ViewMain with preserved selection, got view=%s key=%q", s.CurrentView().Kind, s.SelectedKey)
	}

	// Jump via Tab into Feed and select Project Alpha's active request ("req:r1").
	s.HandleKey(Key{Code: KeyTab}, 24)
	if s.SelectedKey != "req:r2" {
		t.Fatalf("Tab from attention must land on first feed row req:r2, got %q", s.SelectedKey)
	}
	s.HandleKey(Key{Code: KeyDown}, 24)
	if s.SelectedKey != "req:r1" {
		t.Fatalf("expected selection on req:r1, got %q", s.SelectedKey)
	}

	// External CLI answer removes question d1 from Attention (above req:r1 in selectable rows).
	updated := makeSampleSnapshot()
	updated.Attention = updated.Attention[1:]
	updated.TotalQuestions = 0
	s.ApplySnapshot(updated, nil)
	if s.SelectedKey != "req:r1" {
		t.Fatalf("selection jumped after external answer removed an item above it: got %q, want req:r1", s.SelectedKey)
	}

	// Toggle completed requests expanded via 'c'.
	s.HandleKey(Key{Code: KeyRune, Rune: 'c'}, 24)
	if !s.DoneExpanded {
		t.Fatal("expected 'c' to expand completed requests")
	}
	if s.SelectedKey != "req:r1" {
		t.Fatalf("expanding completed requests must preserve current selection, got %q", s.SelectedKey)
	}
}

// TestRenderStatesAndResize verifies distinct rendering of loading, empty, fresh,
// incomplete metrics, and disconnect states, plus strict column/row clamping at narrow widths.
func TestRenderStatesAndResize(t *testing.T) {
	now := time.Date(2026, 12, 15, 23, 50, 2, 0, time.UTC)

	// 1. Loading state.
	s := NewState("http://127.0.0.1:7331")
	loadingText := strings.Join(RenderPlainLines(s, 80, 24, now), "\n")
	if !strings.Contains(loadingText, "Загрузка") {
		t.Fatalf("expected loading indicator, got:\n%s", loadingText)
	}

	// 2. Empty / no data state (still distinguishes empty active projects).
	s.ApplySnapshot(OverviewSnapshot{
		FetchedAt: now,
		Projects:  []ProjectOverview{{ID: "p-empty", Name: "ПустойПроект", Empty: true}},
	}, nil)
	emptyText := strings.Join(RenderPlainLines(s, 80, 24, now), "\n")
	if !strings.Contains(emptyText, "Нет данных") || !strings.Contains(emptyText, "ПустойПроект (пуст)") {
		t.Fatalf("expected no-data badge and empty project marker, got:\n%s", emptyText)
	}

	// 3. Fresh data with incomplete metrics + narrow resize clamping.
	snap := makeSampleSnapshot()
	snap.IncompleteMetrics = true
	snap.ActiveRequests[1].TokensIncomplete = true
	s.ApplySnapshot(snap, nil)
	narrowLines := RenderPlainLines(s, 58, 18, now)
	if len(narrowLines) != 18 {
		t.Fatalf("expected exact 18 lines, got %d", len(narrowLines))
	}
	for i, line := range narrowLines {
		if DisplayWidth(line) > 58 {
			t.Fatalf("line %d exceeded width 58 (%d): %q", i, DisplayWidth(line), line)
		}
	}
	joined := strings.Join(narrowLines, "\n")
	if !strings.Contains(joined, "неполн.") || !strings.Contains(joined, "Вопросы: 1") || !strings.Contains(joined, "Блокировки: 1") || !strings.Contains(joined, "Гамма (пуст)") {
		t.Fatalf("expected incomplete indicator, both attention counts, and empty project in narrow 58x18 view, got:\n%s", joined)
	}
	veryNarrow := RenderPlainLines(s, 36, 14, now)
	for i, line := range veryNarrow {
		if DisplayWidth(line) > 36 {
			t.Fatalf("line %d exceeded width 36 (%d): %q", i, DisplayWidth(line), line)
		}
	}
	veryNarrowText := strings.Join(veryNarrow, "\n")
	if !strings.Contains(veryNarrowText, "вопр 1") || !strings.Contains(veryNarrowText, "блок 1") {
		t.Fatalf("expected compact question and blocker counts at 36x14, got:\n%s", veryNarrowText)
	}

	// 4. Connection loss keeps prior data visible while showing disconnect banner.
	s.ApplySnapshot(OverviewSnapshot{}, ErrUnavailable)
	discText := strings.Join(RenderPlainLines(s, 90, 24, now), "\n")
	if !strings.Contains(discText, "Связь потеряна") || !strings.Contains(discText, "Реализовать парсер") {
		t.Fatalf("expected disconnect banner with retained snapshot data, got:\n%s", discText)
	}
}

// TestKeyReaderEscapeSequencesAndCyrillic checks arrow keys, bare Esc disambiguation,
// Ctrl+C, and Russian keyboard shortcuts.
func TestKeyReaderEscapeSequencesAndCyrillic(t *testing.T) {
	input := bytes.NewBuffer([]byte("\x1b[A\x1b[B\t\rс\x03"))
	ch := StartKeyReader(input)
	var got []Key
	for k := range ch {
		got = append(got, k)
	}
	want := []Key{
		{Code: KeyUp},
		{Code: KeyDown},
		{Code: KeyTab},
		{Code: KeyEnter},
		{Code: KeyRune, Rune: 'с'},
		{Code: KeyCtrlC},
	}
	if len(got) != len(want) {
		t.Fatalf("decoded %d keys (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("key[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Standalone Esc must decode to KeyEsc after EOF/timeout without hanging.
	escCh := StartKeyReader(bytes.NewBuffer([]byte{0x1b}))
	k, ok := <-escCh
	if !ok || k.Code != KeyEsc {
		t.Fatalf("expected standalone KeyEsc, got ok=%v key=%+v", ok, k)
	}
}
