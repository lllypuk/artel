package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/notifications"
	"github.com/lllypuk/artel/internal/store"
)

func TestFormatRequestOutcomeTextUnit(t *testing.T) {
	sha := strings.Repeat("a", 40)
	cardID := uuid.NewV4().String()

	t.Run("completed with multiline summary and sanitization", func(t *testing.T) {
		rawSummary := "Изменено:\r\n- добавлен текстовый режим \x1b[31mCLI\x1b[0m\u202e\x07\n- \x1b]0;evil-title\x07сохранены переносы\n\nПроверено: make lint test build\n"
		outcome := &domain.RequestOutcome{
			Workspace: &domain.RequestWorkspace{
				BaseRevision: strings.Repeat("b", 40),
				Branch:       "artel/request/1234\x1b[32m\nforged",
				Path:         "/tmp/artel worktrees/req-1\x07",
				State:        store.RequestWorkspaceReady,
			},
			Result: &domain.RequestResult{
				Cards:        []domain.VerifiedCard{{CardID: cardID, Version: 4, Revision: sha}},
				Revision:     sha,
				Verification: "RAW-VERIFICATION-ONLY-IN-JSON",
				Summary:      rawSummary,
				Author:       domain.Coordinator,
				CreatedAt:    "2026-12-14T00:00:00Z",
			},
		}

		got := formatRequestOutcomeText(outcome)
		want := strings.Join([]string{
			"Изменено:",
			"- добавлен текстовый режим CLI",
			"- сохранены переносы",
			"",
			"Проверено: make lint test build",
			"",
			"Проверенная ревизия: " + sha,
			"Ветка: artel/request/1234 forged",
			"Рабочая копия: /tmp/artel worktrees/req-1",
			localDeliveryNotice,
		}, "\n")
		if got != want {
			t.Fatalf("unexpected formatted outcome:\ngot:\n%q\nwant:\n%q", got, want)
		}
		for _, forbidden := range []string{"RAW-VERIFICATION-ONLY-IN-JSON", cardID, "\x1b", "\x07", "\u202e", "\r"} {
			if strings.Contains(got, forbidden) {
				t.Fatalf("formatted outcome leaked %q:\n%q", forbidden, got)
			}
		}
	})

	t.Run("legacy result without summary falls back to verification", func(t *testing.T) {
		outcome := &domain.RequestOutcome{
			Workspace: &domain.RequestWorkspace{
				Branch: "artel/request/legacy",
				Path:   "/tmp/legacy-wt",
				State:  store.RequestWorkspaceReady,
			},
			Result: &domain.RequestResult{
				Cards:        []domain.VerifiedCard{{CardID: cardID, Version: 4, Revision: sha}},
				Revision:     sha,
				Verification: "make check passed\x1b[31m!\x1b[0m",
				Author:       domain.Coordinator,
			},
		}

		got := formatRequestOutcomeText(outcome)
		want := strings.Join([]string{
			"Сохранённый итог для владельца отсутствует.",
			"",
			"Проверка:",
			"make check passed!",
			"",
			"Проверенная ревизия: " + sha,
			"Ветка: artel/request/legacy",
			"Рабочая копия: /tmp/legacy-wt",
			localDeliveryNotice,
		}, "\n")
		if got != want {
			t.Fatalf("unexpected legacy formatted outcome:\ngot:\n%q\nwant:\n%q", got, want)
		}
		if strings.Contains(got, cardID) {
			t.Fatalf("legacy text output should omit card list: %q", got)
		}
	})

	t.Run("open request without result makes no status assumption", func(t *testing.T) {
		if got := formatRequestOutcomeText(nil); got != "Результат запроса ещё не записан." {
			t.Fatalf("unexpected nil outcome text: %q", got)
		}
		got := formatRequestOutcomeText(&domain.RequestOutcome{
			Workspace: &domain.RequestWorkspace{
				Branch: "artel/request/open",
				Path:   "/tmp/open-wt",
				State:  store.RequestWorkspaceReady,
			},
		})
		want := "Результат запроса ещё не записан.\nВетка: artel/request/open\nРабочая копия: /tmp/open-wt"
		if got != want {
			t.Fatalf("unexpected open outcome text:\ngot:\n%q\nwant:\n%q", got, want)
		}
	})
}

func TestRequestResultAndNotificationDetailsTextModeCLI(t *testing.T) {
	t.Setenv("ARTEL_REQUEST_CREDENTIAL_FILE", "")
	h := newRestartableEventHarness(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initCLIGitRepo(t, repoDir)

	projName := "CLI Summary Format"
	projRes, err := app.New(h.store).Execute(t.Context(), uuid.NewV4().String(), "POST", "/v1/projects", app.Command{
		Action: app.CreateProject, Name: &projName, RootPath: &repoDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	if err := json.Unmarshal(projRes.Body, &proj); err != nil {
		t.Fatal(err)
	}

	var req domain.Request
	reqOut, _ := callRequestsCLI(t, 0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", proj.ID, "--protocol", domain.RequestProtocolReviewFlow, "--goal", "Итог по нескольким карточкам")
	if err := json.Unmarshal([]byte(reqOut), &req); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Dir(h.tokenPath)
	coordGrant := filepath.Join(priv, "coord.grant")
	callRequestsCLI(t, 0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--participant", "coordinator", "--output", coordGrant)

	// Flag validation errors.
	callRequestsCLI(t, 2, "result", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--format", "yaml")
	callRequestsCLI(t, 2, "result", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--format", "")
	callRequestsCLI(t, 2, "show", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--format", "text")
	callNotificationsCLI(t, 2, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", uuid.NewV4().String(), "--format", "yaml")
	callNotificationsCLI(t, 2, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", uuid.NewV4().String(), "--format", "")

	// Open request before start: no result yet, separated status lines clearly show not_ready.
	openText, _ := callRequestsCLI(t, 0, "result", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--format", "text")
	for _, want := range []string{
		"Результат запроса ещё не записан.",
		"Приёмка карточек: no_cards",
		"Готовность к проверке: not_required",
		"Окружение: available",
		"Готовность результата: not_ready",
	} {
		if !strings.Contains(openText, want) {
			t.Fatalf("expected %q in open result text: %q", want, openText)
		}
	}

	var started domain.Request
	startOut, _ := callRequestsCLI(t, 0, "start", "--endpoint", h.srv.URL, "--agent-file", coordGrant)
	if err := json.Unmarshal([]byte(startOut), &started); err != nil || started.Workspace == nil {
		t.Fatalf("unexpected start output: %s (%v)", startOut, err)
	}

	sess := uuid.NewV4().String()
	callNotificationsCLI(t, 0, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--client", "agterm", "--session", sess)

	// Ask an owner decision and verify --format text rejects decision_requested with a JSON hint.
	decOut, _ := callRequestsCLI(t, 0, "ask", "--endpoint", h.srv.URL, "--agent-file", coordGrant,
		"--question", "Выбрать формат?", "--scope", "cli", "--option", "text", "--option", "json", "--recommendation", "json")
	var dec domain.RequestDecision
	if err := json.Unmarshal([]byte(decOut), &dec); err != nil {
		t.Fatal(err)
	}
	decNotifsOut, _ := callNotificationsCLI(t, 0, "list", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--kind", "decision_requested")
	var decPage store.NotificationPage
	if err := json.Unmarshal([]byte(decNotifsOut), &decPage); err != nil || len(decPage.Notifications) != 1 {
		t.Fatalf("expected 1 decision notification: %s (%v)", decNotifsOut, err)
	}
	decNotifID := decPage.Notifications[0].ID
	_, decTextErr := callNotificationsCLI(t, 1, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", decNotifID, "--format", "text")
	if !strings.Contains(decTextErr, "request_completed") || !strings.Contains(decTextErr, "--format json") {
		t.Fatalf("expected clear JSON hint for decision_requested text mode, got %q", decTextErr)
	}
	// JSON default and explicit --format json still work on decision_requested.
	decDetailsDefault, _ := callNotificationsCLI(t, 0, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", decNotifID)
	decDetailsExplicit, _ := callNotificationsCLI(t, 0, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", decNotifID, "--format", "json")
	if decDetailsDefault != decDetailsExplicit || !strings.Contains(decDetailsDefault, "Выбрать формат?") {
		t.Fatalf("unexpected decision details JSON:\ndefault=%s\nexplicit=%s", decDetailsDefault, decDetailsExplicit)
	}
	callRequestsCLI(t, 0, "answer", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--decision", dec.ID, "--choice", "json")

	// Complete two dependent cards and close with a Russian multiline summary containing an ANSI escape.
	tipSHA, card1ID, card2ID := completeTwoCardsInCLI(t, h, req.ID, started.Workspace.Path, priv, coordGrant)
	rawSummary := "Изменено: добавлен общий текстовый вывод \x1b[33mитога\x1b[0m.\nПроверено: make lint test build.\nОграничения: только локальная ветка."
	rawVerification := "INTERNAL-VERIFICATION-PROOF-999"
	callRequestsCLI(t, 0, "close", "--endpoint", h.srv.URL, "--agent-file", coordGrant,
		"--revision", tipSHA, "--verification", rawVerification, "--summary", rawSummary,
		"--card-version", card1ID+"@4", "--card-version", card2ID+"@4")

	// Restart daemon/store to prove durable re-read without model invocation.
	h.stopStore()
	h.startStore()

	assertCompletedTextAndJSONAfterRestart(t, h, req.ID, coordGrant, started.Workspace, tipSHA, card1ID, card2ID, rawSummary, rawVerification)
	assertWorkBlockedTextModeDiagnostic(t, h, proj.ID, priv)
}

func assertCompletedTextAndJSONAfterRestart(t *testing.T, h *restartableEventHarness, reqID, coordGrant string, ws *domain.RequestWorkspace, tipSHA, card1ID, card2ID, rawSummary, rawVerification string) {
	t.Helper()
	compNotifID := assertCompletedJSONAndSignal(t, h, reqID, tipSHA, rawSummary, rawVerification)
	assertCompletedTextAndAuth(t, h, reqID, compNotifID, coordGrant, ws, tipSHA, card1ID, card2ID, rawVerification)
}

func assertCompletedJSONAndSignal(t *testing.T, h *restartableEventHarness, reqID, tipSHA, rawSummary, rawVerification string) string {
	t.Helper()
	// Default JSON preserves raw summary, verification, cards, and workspace.
	resDefaultJSON, _ := callRequestsCLI(t, 0, "result", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID)
	resExplicitJSON, _ := callRequestsCLI(t, 0, "result", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--format", "json")
	if resDefaultJSON != resExplicitJSON {
		t.Fatalf("default and --format json differ:\n%s\nvs\n%s", resDefaultJSON, resExplicitJSON)
	}
	var outcome domain.RequestOutcome
	if err := json.Unmarshal([]byte(resDefaultJSON), &outcome); err != nil || outcome.Result == nil ||
		outcome.Result.Summary != rawSummary || outcome.Result.Verification != rawVerification || len(outcome.Result.Cards) != 2 {
		t.Fatalf("unexpected JSON outcome after restart: %s (%v)", resDefaultJSON, err)
	}

	compNotifsOut, _ := callNotificationsCLI(t, 0, "list", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--kind", "request_completed")
	var compPage store.NotificationPage
	if err := json.Unmarshal([]byte(compNotifsOut), &compPage); err != nil || len(compPage.Notifications) != 1 {
		t.Fatalf("expected 1 request_completed notification: %s (%v)", compNotifsOut, err)
	}
	compNotif := compPage.Notifications[0]

	// Opaque signal still contains zero summary prose.
	sig, err := notifications.FormatNotificationSignal(compNotif)
	if err != nil || !notifications.IsOpaqueNotificationSignal(sig) || strings.Contains(sig, "итога") || strings.Contains(sig, tipSHA) {
		t.Fatalf("unexpected opaque signal: %q err=%v", sig, err)
	}

	// Notifications details JSON default remains unchanged.
	compDetailsJSON, _ := callNotificationsCLI(t, 0, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", compNotif.ID)
	var det notifications.NotificationDetails
	if err := json.Unmarshal([]byte(compDetailsJSON), &det); err != nil || det.Outcome == nil || det.Outcome.Result == nil ||
		det.Outcome.Result.Summary != rawSummary || det.DeliveryBoundary != "local_git_revision_only" {
		t.Fatalf("unexpected request_completed details JSON: %s (%v)", compDetailsJSON, err)
	}
	return compNotif.ID
}

func assertCompletedTextAndAuth(t *testing.T, h *restartableEventHarness, reqID, compNotifID, coordGrant string, ws *domain.RequestWorkspace, tipSHA, card1ID, card2ID, rawVerification string) {
	t.Helper()
	// Text mode in requests result and notifications details (request_completed) match verbatim.
	resText, _ := callRequestsCLI(t, 0, "result", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--format", "text")
	notifText, _ := callNotificationsCLI(t, 0, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", compNotifID, "--format", "text")
	if resText != notifText {
		t.Fatalf("requests result and notifications details text outputs differ:\nresult:\n%s\ndetails:\n%s", resText, notifText)
	}
	for _, mustHave := range []string{
		"Изменено: добавлен общий текстовый вывод итога.",
		"Проверено: make lint test build.",
		"Ограничения: только локальная ветка.",
		"Проверенная ревизия: " + tipSHA,
		"Ветка: " + ws.Branch,
		"Рабочая копия: " + ws.Path,
		localDeliveryNotice,
	} {
		if !strings.Contains(resText, mustHave) {
			t.Fatalf("missing %q in text output:\n%s", mustHave, resText)
		}
	}
	for _, mustOmit := range []string{rawVerification, card1ID, card2ID, "\x1b"} {
		if strings.Contains(resText, mustOmit) {
			t.Fatalf("text output should omit %q:\n%s", mustOmit, resText)
		}
	}

	// Auth boundaries stay enforced in text mode.
	callNotificationsCLI(t, 2, "details", "--endpoint", h.srv.URL, "--agent-file", coordGrant, "--notification", compNotifID, "--format", "text")
	callNotificationsCLI(t, 1, "details", "--endpoint", h.srv.URL, "--token-file", filepath.Join(t.TempDir(), "missing.token"), "--notification", compNotifID, "--format", "text")
	callRequestsCLI(t, 1, "result", "--endpoint", h.srv.URL, "--token-file", filepath.Join(t.TempDir(), "missing.token"), "--request", reqID, "--format", "text")
}

func assertWorkBlockedTextModeDiagnostic(t *testing.T, h *restartableEventHarness, projID, priv string) {
	t.Helper()
	var req domain.Request
	reqOut, _ := callRequestsCLI(t, 0, "create", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--project", projID, "--goal", "Blocked notification text diagnostic")
	if err := json.Unmarshal([]byte(reqOut), &req); err != nil {
		t.Fatal(err)
	}
	coordGrant := filepath.Join(priv, "blocked-coord.grant")
	callRequestsCLI(t, 0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--participant", "coordinator", "--output", coordGrant)
	callRequestsCLI(t, 0, "start", "--endpoint", h.srv.URL, "--agent-file", coordGrant)
	callNotificationsCLI(t, 0, "bind", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--client", "agterm", "--session", uuid.NewV4().String())

	claimed, err := h.store.ClaimACP(t.Context(), projID)
	if err != nil || claimed == nil {
		t.Fatalf("ClaimACP: %+v %v", claimed, err)
	}
	if err := h.store.FinishACP(t.Context(), claimed, "coordinator blocked"); err != nil {
		t.Fatal(err)
	}
	listOut, _ := callNotificationsCLI(t, 0, "list", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", req.ID, "--kind", "work_blocked")
	var page store.NotificationPage
	if err := json.Unmarshal([]byte(listOut), &page); err != nil || len(page.Notifications) != 1 {
		t.Fatalf("expected 1 work_blocked notification: %s (%v)", listOut, err)
	}
	notifID := page.Notifications[0].ID
	_, errText := callNotificationsCLI(t, 1, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notifID, "--format", "text")
	if !strings.Contains(errText, "request_completed") || !strings.Contains(errText, "work_blocked") || !strings.Contains(errText, "--format json") {
		t.Fatalf("expected clear JSON hint for work_blocked text mode, got %q", errText)
	}
	jsonOut, _ := callNotificationsCLI(t, 0, "details", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--notification", notifID)
	if !strings.Contains(jsonOut, `"kind":"work_blocked"`) {
		t.Fatalf("expected work_blocked JSON details: %s", jsonOut)
	}
}

func completeTwoCardsInCLI(t *testing.T, h *restartableEventHarness, reqID, worktreePath, priv, coordGrant string) (string, string, string) {
	t.Helper()
	var c1, c2 domain.RequestCard
	c1Out, _ := callRequestsCLI(t, 0, "add-card", "--endpoint", h.srv.URL, "--agent-file", coordGrant, "--title", "Card 1")
	if err := json.Unmarshal([]byte(c1Out), &c1); err != nil {
		t.Fatal(err)
	}
	c2Out, _ := callRequestsCLI(t, 0, "add-card", "--endpoint", h.srv.URL, "--agent-file", coordGrant, "--title", "Card 2", "--depends-on", c1.ID)
	if err := json.Unmarshal([]byte(c2Out), &c2); err != nil {
		t.Fatal(err)
	}

	commitCard := func(card domain.RequestCard, file, content string) string {
		devGrant := filepath.Join(priv, card.ID+".grant")
		callRequestsCLI(t, 0, "credential", "--endpoint", h.srv.URL, "--token-file", h.tokenPath, "--request", reqID, "--participant", card.ID, "--output", devGrant)
		callRequestsCLI(t, 0, "move", "--endpoint", h.srv.URL, "--agent-file", devGrant, "--card", card.ID, "--state", "development", "--expected-version", "1")
		if err := os.WriteFile(filepath.Join(worktreePath, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLIGit(t, worktreePath, "add", file)
		runCLIGit(t, worktreePath, "-c", "user.name=CLI", "-c", "user.email=cli@example.invalid", "commit", "-qm", "commit "+file)
		sha := runCLIGit(t, worktreePath, "rev-parse", "HEAD")
		callRequestsCLI(t, 0, "move", "--endpoint", h.srv.URL, "--agent-file", devGrant, "--card", card.ID, "--state", "review", "--expected-version", "2", "--revision", sha)
		callRequestsCLI(t, 0, "move", "--endpoint", h.srv.URL, "--agent-file", coordGrant, "--card", card.ID, "--state", "review", "--review-action", "accept", "--expected-version", "3", "--reason", "verified "+file)
		return sha
	}

	_ = commitCard(c1, "one.txt", "one\n")
	tip := commitCard(c2, "two.txt", "two\n")
	return tip, c1.ID, c2.ID
}
