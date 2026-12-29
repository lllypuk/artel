package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const reworkUsageText = `Использование: artel rework N "Комментарий" [--request-id UUID] [--endpoint URL] [--token-file PATH]

Создаёт follow-up задачу от завершённого (done) запроса #N с проверенной ревизией.
Номер отдельной карточки #N отклоняется без POST (follow-up создаётся от всего запроса).
Для открытых/заблокированных задач НЕ отправляет скрытых POST-запросов:
показывает доступные действия и предупреждает о последствиях wake-сообщений.`

type reworkOptions struct {
	ref       string
	comment   string
	requestID string
	endpoint  string
	tokenFile string
}

func parseReworkArgs(args []string, out io.Writer) (reworkOptions, bool, int, string) {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, reworkUsageText)
		return reworkOptions{}, true, 0, ""
	}
	opts := reworkOptions{
		endpoint:  strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")),
		tokenFile: strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")),
	}
	fs := flag.NewFlagSet("artel rework", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.requestID, "request-id", "", "explicit idempotency UUID for recovery")
	fs.StringVar(&opts.endpoint, "endpoint", opts.endpoint, "local daemon URL")
	fs.StringVar(&opts.tokenFile, "token-file", opts.tokenFile, "owner token file")
	reordered := reorderFlags(args,
		map[string]bool{},
		map[string]bool{"request-id": true, "endpoint": true, "token-file": true},
	)
	if err := fs.Parse(reordered); err != nil || fs.NArg() != 2 || strings.TrimSpace(fs.Arg(1)) == "" {
		return reworkOptions{}, false, 2, `ожидается artel rework N "Комментарий" (используйте artel rework --help)`
	}
	if opts.endpoint != "" && local.Endpoint(opts.endpoint) != nil {
		return reworkOptions{}, false, 2, "некорректный --endpoint"
	}
	if opts.requestID != "" && !isCanonicalUUID(opts.requestID) {
		return reworkOptions{}, false, 2, "--request-id должен быть каноническим UUID"
	}
	opts.ref = fs.Arg(0)
	opts.comment = strings.TrimSpace(fs.Arg(1))
	return opts, false, 0, ""
}

func reworkCmd(args []string, out, errOut io.Writer) int {
	opts, handled, code, errMsg := parseReworkArgs(args, out)
	if handled {
		return code
	}
	if errMsg != "" {
		_, _ = fmt.Fprintln(errOut, "artel rework:", errMsg)
		return code
	}

	ctx := context.Background()
	client, state, err := probeDaemon(ctx, opts.endpoint, opts.tokenFile)
	if state != daemonReady {
		_, _ = fmt.Fprintf(errOut, "artel rework: %v\n", err)
		return 1
	}
	defer client.close()

	ref, err := client.resolveRequestRef(ctx, opts.ref)
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel rework: %v\n", err)
		return 1
	}
	if isCardRef(ref) {
		return printReworkRejectedForCard(errOut, ref, opts)
	}
	label := formatRefLabel(ref)
	retryRefArg := ref.RequestID
	if ref.ShortID > 0 {
		retryRefArg = fmt.Sprintf("%d", ref.ShortID)
	}
	// Guard open->done race between by-number lookup and show: if the task was
	// not already done when resolved, NEVER send POST /follow-up (0 POST).
	if ref.State != "done" {
		return printReworkRejectedForState(errOut, label, ref.RequestID, retryRefArg, ref.State)
	}
	var req domain.Request
	if err := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID, &req); err != nil {
		_, _ = fmt.Fprintf(errOut, "artel rework: %v\n", err)
		return 1
	}

	// Strict v0.8.0 contract: artel rework works ONLY for done -> follow-up.
	// Open/blocked tasks NEVER send any POST (no hidden message/move).
	if req.State != "done" {
		return printReworkRejectedForState(errOut, label, req.ID, retryRefArg, req.State)
	}
	if req.Result == nil || !isHexRevision(req.Result.Revision) {
		_, _ = fmt.Fprintf(errOut, "artel rework: у задачи %s отсутствует проверенная ревизия результата; follow-up невозможен.\n", label)
		return 1
	}

	return submitReworkFollowUp(ctx, client, req, label, opts.comment, opts.requestID, opts.endpoint, opts.tokenFile, out, errOut)
}

func printReworkRejectedForCard(errOut io.Writer, ref domain.RequestNumberLookup, opts reworkOptions) int {
	parentLbl := formatParentRequestLabel(ref)
	parentArg := parentRequestCLIArg(ref)
	if ref.State == "done" {
		var flags []string
		if opts.requestID != "" {
			flags = append(flags, "--request-id", shellQuote(opts.requestID))
		}
		flags = appendConnectionRecoveryFlags(flags, opts.endpoint, opts.tokenFile)
		prefix := "artel rework"
		if len(flags) > 0 {
			prefix += " " + strings.Join(flags, " ")
		}
		_, _ = fmt.Fprintf(errOut, "artel rework: #%d — карточка запроса %s; follow-up создаётся от всего запроса и не отправлял POST. Выполните:\n  %s -- %s %s\n",
			ref.ShortID, parentLbl, prefix, shellQuote(parentArg), shellQuote(opts.comment))
		return 1
	}
	if domain.IsRequestClosed(ref.State) {
		_, _ = fmt.Fprintf(errOut, "artel rework: #%d — карточка запроса %s (закрыт в состоянии %s без локальной проверенной ревизии); создайте новую задачу через artel run.\n",
			ref.ShortID, parentLbl, ref.State)
		return 1
	}
	retryFlags := appendConnectionRecoveryFlags(nil, opts.endpoint, opts.tokenFile)
	retryPrefix := "artel retry"
	if len(retryFlags) > 0 {
		retryPrefix += " " + strings.Join(retryFlags, " ")
	}
	_, _ = fmt.Fprintf(errOut, "artel rework: #%d — карточка открытого запроса %s (state=%s). artel rework работает строго для завершённых запросов (done → follow-up) и не отправлял POST.\n",
		ref.ShortID, parentLbl, ref.State)
	_, _ = fmt.Fprintln(errOut, "Доступные действия:")
	_, _ = fmt.Fprintf(errOut, "  • Проверить состояние: artel status / artelctl requests show --request %s\n", ref.RequestID)
	_, _ = fmt.Fprintf(errOut, "  • Переключить агента на этой карточке: %s --agent <профиль> -- %d\n", retryPrefix, ref.ShortID)
	_, _ = fmt.Fprintf(errOut, "  • Отправить инструкцию вручную: artelctl requests message --request %s --recipient %s --text \"...\"\n", ref.RequestID, ref.CardID)
	_, _ = fmt.Fprintln(errOut, "Внимание: requests message не является нейтральной заметкой — он снимает текущий блок, сбрасывает backoff и будит платный ход агента без expected_block_event_id.")
	return 1
}

func printReworkRejectedForState(errOut io.Writer, label, reqID, retryRefArg, state string) int {
	if domain.IsRequestClosed(state) {
		_, _ = fmt.Fprintf(errOut, "artel rework: задача %s закрыта в состоянии %s без локальной проверенной ревизии; создайте новую задачу через artel run.\n", label, state)
		return 1
	}
	_, _ = fmt.Fprintf(errOut, "artel rework: задача %s ещё открыта (state=%s). artel rework работает строго для завершённых задач (done → follow-up) и не отправлял POST.\n", label, state)
	_, _ = fmt.Fprintln(errOut, "Доступные действия:")
	_, _ = fmt.Fprintf(errOut, "  • Проверить состояние: artel status / artelctl requests show --request %s\n", reqID)
	_, _ = fmt.Fprintf(errOut, "  • Переключить агента при ACP-блоке: artel retry %s --agent <профиль>\n", retryRefArg)
	_, _ = fmt.Fprintf(errOut, "  • Отправить инструкцию вручную: artelctl requests message --request %s --recipient <участник> --text \"...\"\n", reqID)
	_, _ = fmt.Fprintln(errOut, "Внимание: requests message не является нейтральной заметкой — он снимает текущий блок, сбрасывает backoff и будит платный ход агента без expected_block_event_id.")
	return 1
}

func submitReworkFollowUp(ctx context.Context, client *artelClient, req domain.Request, label, comment, explicitKey, endpoint, tokenFile string, out, errOut io.Writer) int {
	key := explicitKey
	if key == "" {
		key = uuid.NewV4().String()
	}
	var fu domain.FollowUpCreateResult
	if err := client.postJSON(ctx, "/acp/v1/requests/"+req.ID+"/follow-up", key, map[string]any{"goal": comment}, &fu); err != nil {
		var stErr *apiHTTPStatusError
		if errors.As(err, &stErr) {
			if stErr.Status == http.StatusConflict {
				_, _ = fmt.Fprintf(errOut, "artel rework: конфликт (HTTP 409): %s\n", stErr.Message)
				return 1
			}
			_, _ = fmt.Fprintf(errOut, "artel rework: ошибка создания follow-up: %v\n", stErr)
			return 1
		}
		flags := appendConnectionRecoveryFlags([]string{"--request-id", shellQuote(key)}, endpoint, tokenFile)
		_, _ = fmt.Fprintf(errOut, "artel rework: потерян ответ от arteld (%v). Для безопасного повтора выполните:\n", err)
		_, _ = fmt.Fprintf(errOut, "  artel rework %s -- %s %s\n", strings.Join(flags, " "), shellQuote(req.ID), shellQuote(comment))
		return 1
	}
	childLabel := fu.Request.ID
	if fu.Request.ShortID > 0 {
		childLabel = fmt.Sprintf("#%d", fu.Request.ShortID)
	}
	_, _ = fmt.Fprintf(out, "%s Создан follow-up от задачи %s.\n", childLabel, label)
	return 0
}
