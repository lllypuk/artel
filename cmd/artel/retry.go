package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/tui"
)

const retryUsageText = `Использование: artel retry N --agent ПРОФИЛЬ [--card CARD_UUID | --role coordinator|developer] [--block-event-id UUID] [--profile-version HEX64] [--request-id UUID]

Переключает ACP-профиль исполнителя (switch-executor) на открытой задаче #N
и снимает активный ACP-блок (при совпадении expected_block_event_id).
Не используется как универсальный повтор revmux-ревью или проверок.

На многокарточных задачах обязательно укажите --card или --role явно.`

type retryOptions struct {
	ref            string
	agent          string
	profileVersion string
	cardID         string
	role           string
	blockEventID   string
	requestID      string
	endpoint       string
	tokenFile      string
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
	if opts.profileVersion != "" && !domain.ValidProfileVersion(opts.profileVersion) {
		return "--profile-version должен быть 64-символьным hex-дайджестом"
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
	fs.StringVar(&opts.profileVersion, "profile-version", "", "exact 64-hex profile digest for recovery replay")
	fs.StringVar(&opts.cardID, "card", "", "target card UUID")
	fs.StringVar(&opts.role, "role", "", "target role (coordinator or developer)")
	fs.StringVar(&opts.blockEventID, "block-event-id", "", "expected active ACP block_event_id")
	fs.StringVar(&opts.requestID, "request-id", "", "explicit idempotency UUID for recovery")
	fs.StringVar(&opts.endpoint, "endpoint", opts.endpoint, "local daemon URL")
	fs.StringVar(&opts.tokenFile, "token-file", opts.tokenFile, "owner token file")
	reordered := reorderFlags(args,
		map[string]bool{},
		map[string]bool{
			"agent": true, "profile-version": true, "card": true, "role": true,
			"block-event-id": true, "request-id": true, "endpoint": true, "token-file": true,
		},
	)
	if err := fs.Parse(reordered); err != nil || fs.NArg() != 1 {
		return retryOptions{}, false, 2, "ожидается artel retry N --agent ПРОФИЛЬ (используйте artel retry --help)"
	}
	opts.ref = strings.TrimSpace(fs.Arg(0))
	opts.agent = strings.TrimSpace(opts.agent)
	opts.profileVersion = strings.TrimSpace(opts.profileVersion)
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
			cardList = append(cardList, fmt.Sprintf("%s (%s)", c.ID, tui.SanitizeInline(c.Title)))
		}
	}
	if len(cardList) > 1 {
		return "", "", 2, fmt.Sprintf("в задаче несколько карточек (%s) — укажите явно --card <UUID> или --role developer|coordinator", strings.Join(cardList, "; "))
	}
	return "", "", 2, "укажите цель переключения явно через --card <UUID> или --role coordinator|developer"
}

func checkRetryReceiptBeforeReplay(ctx context.Context, client *artelClient, key string, out, errOut io.Writer) (done bool, code int) {
	var rec store.MutationReceiptStatus
	if err := client.getJSON(ctx, "/acp/v1/receipts/"+key, &rec); err != nil {
		return false, 0
	}
	if !rec.Found {
		return false, 0
	}
	if rec.Method != "ACP" || rec.Path != "switch-executor" {
		_, _ = fmt.Fprintf(errOut, "artel retry: квитанция %s относится к другой операции (%s %s) — повтор запрещён\n", key, rec.Method, rec.Path)
		return true, 1
	}
	if rec.Status == 0 {
		_, _ = fmt.Fprintf(errOut, "artel retry: операция %s ещё выполняется на сервере — повторите проверку чуть позже\n", key)
		return true, 1
	}
	if rec.Status >= 200 && rec.Status < 300 {
		_, _ = fmt.Fprintf(out, "Подтверждено по квитанции (%s): переключение исполнителя уже записано на сервере.\n", key)
		return true, 0
	}
	_, _ = fmt.Fprintf(errOut, "artel retry: квитанция %s зафиксировала отказ сервера (HTTP %d)\n", key, rec.Status)
	return true, 1
}

func hasActiveACPBlockerInOverview(ctx context.Context, client *artelClient, requestID, participant string) (bool, error) {
	openAfter := ""
	for range 20 {
		path := "/v1/overview"
		if openAfter != "" {
			q := url.Values{}
			q.Set("open_after", openAfter)
			path += "?" + q.Encode()
		}
		var ov store.OverviewReport
		if err := client.getJSON(ctx, path, &ov); err != nil {
			return false, err
		}
		for _, b := range ov.Blockers {
			if b.RequestID == requestID && b.Participant == participant && b.BlockSource == domain.RequestBlockSourceACP {
				return true, nil
			}
		}
		if !ov.OpenTruncated || ov.OpenNextAfter == "" || ov.OpenNextAfter == openAfter {
			return false, nil
		}
		openAfter = ov.OpenNextAfter
	}
	return false, nil
}

func lookupActiveACPBlockForRetry(ctx context.Context, client *artelClient, requestID, participant string) (string, error) {
	blocked, err := hasActiveACPBlockerInOverview(ctx, client, requestID, participant)
	if err != nil || !blocked {
		return "", err
	}
	latest := ""
	after := int64(0)
	for range 20 {
		var page store.RequestEventPage
		path := fmt.Sprintf("/acp/v1/events?request_id=%s&after=%d&limit=500", requestID, after)
		if err := client.getJSON(ctx, path, &page); err != nil {
			return "", err
		}
		for _, ev := range page.Events {
			if ev.Participant == participant && ev.Kind == domain.RequestEventWorkBlocked && ev.BlockSource == domain.RequestBlockSourceACP {
				latest = ev.EventID
			}
		}
		if !page.HasMore || page.NextAfter <= after {
			return latest, nil
		}
		after = page.NextAfter
	}
	return "", errors.New("история событий превысила лимит пагинации при поиске активного ACP-блока")
}

func tryExactRetryRecoveryReplay(ctx context.Context, client *artelClient, opts retryOptions, out, errOut io.Writer) (bool, int) {
	if opts.requestID == "" {
		return false, 0
	}
	if done, rc := checkRetryReceiptBeforeReplay(ctx, client, opts.requestID, out, errOut); done {
		return true, rc
	}
	parsed, uErr := uuid.Parse(opts.ref)
	if uErr != nil || parsed.String() != opts.ref || opts.profileVersion == "" || (opts.cardID == "" && opts.role == "") {
		return false, 0
	}
	return true, submitRetrySwitch(ctx, client, opts.ref, opts.ref, opts.requestID, domain.SwitchExecutorInput{
		Profile:              opts.agent,
		Version:              opts.profileVersion,
		CardID:               opts.cardID,
		Role:                 opts.role,
		ExpectedBlockEventID: opts.blockEventID,
	}, out, errOut)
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

	if handled, rc := tryExactRetryRecoveryReplay(ctx, client, opts, out, errOut); handled {
		return rc
	}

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

	profileName, profileVersion, profCode := resolveRetryProfile(ctx, client, opts, errOut)
	if profCode != 0 {
		return profCode
	}

	cardID, role, scopeCode, scopeErr := resolveRetryTargetScope(ctx, client, req, opts)
	if scopeCode != 0 {
		_, _ = fmt.Fprintln(errOut, "artel retry:", scopeErr)
		return scopeCode
	}

	blockEventID := resolveRetryBlockEventID(ctx, client, req.ID, cardID, role, opts.blockEventID)

	key := opts.requestID
	if key == "" {
		key = uuid.NewV4().String()
	}
	return submitRetrySwitch(ctx, client, req.ID, label, key, domain.SwitchExecutorInput{
		Profile:              profileName,
		Version:              profileVersion,
		CardID:               cardID,
		Role:                 role,
		ExpectedBlockEventID: blockEventID,
	}, out, errOut)
}

func resolveRetryBlockEventID(ctx context.Context, client *artelClient, reqID, cardID, role, explicit string) string {
	if explicit != "" {
		return explicit
	}
	participant := cardID
	if participant == "" && role == domain.ExecutorRoleCoordinator {
		participant = domain.Coordinator
	}
	if participant == "" {
		return ""
	}
	if foundID, err := lookupActiveACPBlockForRetry(ctx, client, reqID, participant); err == nil {
		return foundID
	}
	return ""
}

func resolveRetryProfile(ctx context.Context, client *artelClient, opts retryOptions, errOut io.Writer) (name, version string, code int) {
	if opts.profileVersion != "" {
		return opts.agent, opts.profileVersion, 0
	}
	var catalog app.ACPProfileCatalogResponse
	if err := client.getJSON(ctx, "/v1/acp/profiles", &catalog); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel retry: не удалось загрузить каталог профилей: %v\n", err)
		return "", "", 1
	}
	selectedProf, err := selectCatalogProfile(catalog.Profiles, opts.agent, "agent")
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel retry: %v\n", err)
		return "", "", 1
	}
	return selectedProf.Name, selectedProf.Version, 0
}

func submitRetrySwitch(ctx context.Context, client *artelClient, reqID, label, key string, payload domain.SwitchExecutorInput, out, errOut io.Writer) int {
	var res domain.SwitchExecutorResult
	if err := client.postJSON(ctx, "/acp/v1/requests/"+reqID+"/switch-executor", key, payload, &res); err != nil {
		var stErr *apiHTTPStatusError
		if errors.As(err, &stErr) {
			if stErr.Status == http.StatusConflict {
				_, _ = fmt.Fprintf(errOut, "artel retry: конфликт (HTTP 409): %s (повтор не выполнялся автоматически)\n", stErr.Message)
				return 1
			}
			_, _ = fmt.Fprintf(errOut, "artel retry: ошибка switch-executor: %v\n", stErr)
			return 1
		}
		_, _ = fmt.Fprintf(errOut, "artel retry: потерян ответ от arteld (%v). Для безопасного повтора выполните:\n", err)
		flags := []string{
			"--request-id", shellQuote(key),
			"--agent", shellQuote(payload.Profile),
		}
		if payload.Version != "" {
			flags = append(flags, "--profile-version", shellQuote(payload.Version))
		}
		if payload.CardID != "" {
			flags = append(flags, "--card", shellQuote(payload.CardID))
		}
		if payload.Role != "" {
			flags = append(flags, "--role", shellQuote(payload.Role))
		}
		if payload.ExpectedBlockEventID != "" {
			flags = append(flags, "--block-event-id", shellQuote(payload.ExpectedBlockEventID))
		}
		_, _ = fmt.Fprintf(errOut, "  artel retry %s -- %s\n", strings.Join(flags, " "), shellQuote(reqID))
		return 1
	}

	_, _ = fmt.Fprintf(out, "Задача %s: исполнитель (%s=%s) переключён на профиль %s (попытка %d; разблокировано: %d, сброшено: %d).\n",
		label, res.Override.ScopeKind, res.Override.ScopeValue, res.Override.ProfileName, res.Override.AttemptNo,
		len(res.UnblockedParticipants), len(res.ResetParticipants))
	return 0
}
