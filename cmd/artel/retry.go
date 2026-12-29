package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const retryUsageText = `Использование: artel retry N --agent ПРОФИЛЬ [--card CARD_UUID | --role coordinator|developer] [--block-event-id UUID] [--request-id UUID]

Переключает ACP-профиль исполнителя (switch-executor) на открытой задаче #N
и снимает активный ACP-блок (при совпадении expected_block_event_id).
Не используется как универсальный повтор revmux-ревью или проверок.

На многокарточных задачах обязательно укажите --card или --role явно.`

type retryOptions struct {
	ref          string
	agent        string
	cardID       string
	role         string
	blockEventID string
	requestID    string
	endpoint     string
	tokenFile    string
}

func validateOptionalCanonicalUUID(raw, flagName string) string {
	if raw == "" {
		return ""
	}
	if parsed, err := uuid.Parse(raw); err != nil || parsed.String() != raw {
		return flagName + " должен быть каноническим UUID"
	}
	return ""
}

func validateRetryOptions(opts retryOptions) string {
	if opts.agent == "" {
		return "требуется --agent ПРОФИЛЬ"
	}
	if opts.cardID != "" && opts.role != "" {
		return "нельзя одновременно указывать --card и --role"
	}
	if opts.role != "" && opts.role != domain.ExecutorRoleCoordinator && opts.role != domain.ExecutorRoleDeveloper {
		return "--role должен быть coordinator или developer"
	}
	for _, chk := range []struct{ val, name string }{
		{opts.cardID, "--card"},
		{opts.blockEventID, "--block-event-id"},
		{opts.requestID, "--request-id"},
	} {
		if msg := validateOptionalCanonicalUUID(chk.val, chk.name); msg != "" {
			return msg
		}
	}
	if opts.endpoint != "" && local.Endpoint(opts.endpoint) != nil {
		return "некорректный --endpoint"
	}
	return ""
}

func parseRetryArgs(args []string, out io.Writer) (retryOptions, bool, int, string) {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, retryUsageText)
		return retryOptions{}, true, 0, ""
	}
	opts := retryOptions{
		endpoint:  strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")),
		tokenFile: strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")),
	}
	fs := flag.NewFlagSet("artel retry", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.agent, "agent", "", "target ACP profile name")
	fs.StringVar(&opts.cardID, "card", "", "target card UUID")
	fs.StringVar(&opts.role, "role", "", "target role (coordinator or developer)")
	fs.StringVar(&opts.blockEventID, "block-event-id", "", "expected active ACP block_event_id")
	fs.StringVar(&opts.requestID, "request-id", "", "explicit idempotency UUID for recovery")
	fs.StringVar(&opts.endpoint, "endpoint", opts.endpoint, "local daemon URL")
	fs.StringVar(&opts.tokenFile, "token-file", opts.tokenFile, "owner token file")
	if err := fs.Parse(args); err != nil || fs.NArg() != 1 {
		return retryOptions{}, false, 2, "ожидается artel retry N --agent ПРОФИЛЬ (используйте artel retry --help)"
	}
	opts.ref = strings.TrimSpace(fs.Arg(0))
	opts.agent = strings.TrimSpace(opts.agent)
	if msg := validateRetryOptions(opts); msg != "" {
		return retryOptions{}, false, 2, msg
	}
	return opts, false, 0, ""
}

func resolveRetryTargetScope(ctx context.Context, client *artelClient, req domain.Request, opts retryOptions) (cardID, role string, code int, errMsg string) {
	if opts.cardID != "" || opts.role != "" {
		return opts.cardID, opts.role, 0, ""
	}
	var cardsPage struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := client.getJSON(ctx, "/acp/v1/requests/"+req.ID+"/cards?limit=50", &cardsPage); err != nil {
		return "", "", 1, fmt.Sprintf("не удалось получить список карточек: %v", err)
	}
	if len(cardsPage.Items) == 1 {
		var card domain.RequestCard
		if err := json.Unmarshal(cardsPage.Items[0], &card); err == nil && card.ID != "" {
			return card.ID, "", 0, ""
		}
	}
	if len(cardsPage.Items) == 0 && req.ExecutionMode == domain.ExecutionModeDirect {
		return "", domain.ExecutorRoleDeveloper, 0, ""
	}
	var cardList []string
	for _, raw := range cardsPage.Items {
		var c domain.RequestCard
		if json.Unmarshal(raw, &c) == nil && c.ID != "" {
			cardList = append(cardList, fmt.Sprintf("%s (%s)", c.ID, c.Title))
		}
	}
	if len(cardList) > 1 {
		return "", "", 2, fmt.Sprintf("в задаче несколько карточек (%s) — укажите явно --card <UUID> или --role developer|coordinator", strings.Join(cardList, "; "))
	}
	return "", "", 2, "укажите цель переключения явно через --card <UUID> или --role coordinator|developer"
}

func retryCmd(args []string, out, errOut io.Writer) int {
	opts, handled, code, errMsg := parseRetryArgs(args, out)
	if handled {
		return code
	}
	if errMsg != "" {
		_, _ = fmt.Fprintln(errOut, "artel retry:", errMsg)
		return code
	}

	ctx := context.Background()
	client, state, err := probeDaemon(ctx, opts.endpoint, opts.tokenFile)
	if state != daemonReady {
		_, _ = fmt.Fprintf(errOut, "artel retry: %v\n", err)
		return 1
	}
	defer client.close()

	ref, err := client.resolveRequestRef(ctx, opts.ref)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel retry: %v\n", err)
		return 1
	}
	var req domain.Request
	if err := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID, &req); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel retry: %v\n", err)
		return 1
	}
	label := formatRefLabel(ref)
	if req.State != "todo" && req.State != "in_progress" {
		_, _ = fmt.Fprintf(errOut, "artel retry: задача %s уже закрыта (state=%s) — переключение исполнителя невозможно.\n", label, req.State)
		return 1
	}

	var catalog app.ACPProfileCatalogResponse
	if err := client.getJSON(ctx, "/v1/acp/profiles", &catalog); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel retry: не удалось загрузить каталог профилей: %v\n", err)
		return 1
	}
	selectedProf, err := selectCatalogProfile(catalog.Profiles, opts.agent, "agent")
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel retry: %v\n", err)
		return 1
	}

	cardID, role, scopeCode, scopeErr := resolveRetryTargetScope(ctx, client, req, opts)
	if scopeCode != 0 {
		_, _ = fmt.Fprintln(errOut, "artel retry:", scopeErr)
		return scopeCode
	}

	key := opts.requestID
	if key == "" {
		key = uuid.NewV4().String()
	}
	payload := domain.SwitchExecutorInput{
		Profile:              selectedProf.Name,
		Version:              selectedProf.Version,
		CardID:               cardID,
		Role:                 role,
		ExpectedBlockEventID: opts.blockEventID,
	}
	var res domain.SwitchExecutorResult
	if err := client.postJSON(ctx, "/acp/v1/requests/"+req.ID+"/switch-executor", key, payload, &res); err != nil {
		var stErr *apiHTTPStatusError
		if errors.As(err, &stErr) {
			if stErr.Status == http.StatusConflict {
				_, _ = fmt.Fprintf(errOut, "artel retry: конфликт (HTTP 409): %s (повтор не выполнялся автоматически)\n", stErr.Message)
				return 1
			}
			_, _ = fmt.Fprintf(errOut, "artel retry: ошибка switch-executor: %v\n", stErr)
			return 1
		}
		// Lost response: print exact recovery with canonical UUID, original key, target scope, and block event ID (#632).
		_, _ = fmt.Fprintf(errOut, "artel retry: потерян ответ от arteld (%v). Для безопасного повтора выполните:\n", err)
		var flags []string
		flags = append(flags, "--request-id", key, "--agent", opts.agent)
		if cardID != "" {
			flags = append(flags, "--card", cardID)
		}
		if role != "" {
			flags = append(flags, "--role", role)
		}
		if opts.blockEventID != "" {
			flags = append(flags, "--block-event-id", opts.blockEventID)
		}
		_, _ = fmt.Fprintf(errOut, "  artel retry %s %s\n", strings.Join(flags, " "), req.ID)
		return 1
	}

	_, _ = fmt.Fprintf(out, "Задача %s: исполнитель (%s=%s) переключён на профиль %s (попытка %d; разблокировано: %d, сброшено: %d).\n",
		label, res.Override.ScopeKind, res.Override.ScopeValue, res.Override.ProfileName, res.Override.AttemptNo,
		len(res.UnblockedParticipants), len(res.ResetParticipants))
	return 0
}
