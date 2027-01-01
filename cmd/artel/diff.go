package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

const diffUsageText = `Использование: artel diff N [--chain] [--json] [--endpoint URL] [--token-file PATH]

Показывает проверенный unified patch задачи #N (или UUID), полученный read-only
из доверенного Git-хранилища arteld (работает и после очистки worktree).
В task_result_v1 при передаче номера карточки #N показывает изолированный diff
этой задачи (scope=task по умолчанию, или scope=chain с --chain).
В review_flow_v1 при передаче номера карточки #N показывает diff её родительского запроса.

Флаги:
  --chain             Показать объединённый diff цепочки (request: root.base..result; task_result_v1 card: pinned_base..card)
  --json              Вывести структурированный JSON
  --endpoint URL      Адрес локального arteld
  --token-file PATH   Файл токена владельца`

func diffCmd(args []string, out, errOut io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(out, diffUsageText)
		return 0
	}
	fs := flag.NewFlagSet("artel diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	chainScope := fs.Bool("chain", false, "show combined follow-up chain diff")
	asJSON := fs.Bool("json", false, "JSON output")
	endpoint := fs.String("endpoint", strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")), "local daemon URL")
	tokenFile := fs.String("token-file", strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")), "owner token file")
	reordered := reorderFlags(args,
		map[string]bool{"chain": true, "json": true},
		map[string]bool{"endpoint": true, "token-file": true},
	)
	if err := fs.Parse(reordered); err != nil || fs.NArg() != 1 {
		_, _ = fmt.Fprintln(errOut, "artel diff: ожидается номер задачи #N или UUID (используйте artel diff --help)")
		return 2
	}
	if *endpoint != "" && local.Endpoint(*endpoint) != nil {
		_, _ = fmt.Fprintln(errOut, "artel diff: некорректный --endpoint")
		return 2
	}

	ctx := context.Background()
	client, state, err := probeDaemon(ctx, *endpoint, *tokenFile)
	if state != daemonReady {
		_, _ = fmt.Fprintf(errOut, "artel diff: %v\n", err)
		return 1
	}
	defer client.close()

	ref, err := client.resolveRequestRef(ctx, fs.Arg(0))
	if err != nil {
		_, _ = fmt.Fprintf(errOut, "artel diff: %v\n", err)
		return 1
	}

	scope := "local"
	if *chainScope {
		scope = "chain"
	}
	var patch domain.RequestDiffPatch
	useCardDiff := false
	if isCardRef(ref) {
		var req domain.Request
		if err := client.getJSON(ctx, "/acp/v1/requests/"+ref.RequestID, &req); err != nil {
			_, _ = fmt.Fprintf(errOut, "artel diff: %v\n", err)
			return 1
		}
		if req.UsesTaskResult() {
			useCardDiff = true
			cardScope := "task"
			if *chainScope {
				cardScope = "chain"
			}
			if err := client.getJSON(ctx, "/v1/requests/"+ref.RequestID+"/cards/"+ref.CardID+"/diff?scope="+cardScope, &patch); err != nil {
				_, _ = fmt.Fprintf(errOut, "artel diff: %v\n", err)
				return 1
			}
		}
	}
	if !useCardDiff {
		if err := client.getJSON(ctx, "/v1/requests/"+ref.RequestID+"/diff?scope="+scope, &patch); err != nil {
			_, _ = fmt.Fprintf(errOut, "artel diff: %v\n", err)
			return 1
		}
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(patch); err != nil {
			return 1
		}
		return 0
	}
	return printDiffText(out, errOut, ref, patch)
}

func printDiffText(out, errOut io.Writer, ref domain.RequestNumberLookup, patch domain.RequestDiffPatch) int {
	if !patch.Available {
		if isCardRef(ref) {
			_, _ = fmt.Fprintf(errOut, "artel diff: патч для запроса %s (карточка #%d) недоступен (%s)\n", formatParentRequestLabel(ref), ref.ShortID, patch.UnavailableReason)
		} else {
			label := formatRefLabel(ref)
			_, _ = fmt.Fprintf(errOut, "artel diff: патч для задачи %s недоступен (%s)\n", label, patch.UnavailableReason)
		}
		if patch.Note != "" {
			_, _ = fmt.Fprintf(errOut, "Примечание: %s\n", patch.Note)
		}
		return 1
	}
	scopeTitle := "локальный diff задачи"
	if patch.Scope == "chain" {
		if isCardRef(ref) && patch.CardID != "" {
			scopeTitle = "объединённый diff цепочки зависимостей задачи"
		} else {
			scopeTitle = "объединённый diff follow-up-цепочки"
		}
	}
	switch {
	case isCardRef(ref):
		_, _ = fmt.Fprintf(out, "Карточка #%d (запрос %s) · %s · %s · файлов: %d\n", ref.ShortID, formatParentRequestLabel(ref), scopeTitle, patch.Range, patch.ChangedFiles)
	case patch.CardID != "":
		cardShort := patch.CardID
		if len(cardShort) > 8 {
			cardShort = cardShort[:8]
		}
		_, _ = fmt.Fprintf(out, "Задача %s (карточка %s) · %s · %s · файлов: %d\n", formatRefLabel(ref), cardShort, scopeTitle, patch.Range, patch.ChangedFiles)
	default:
		_, _ = fmt.Fprintf(out, "Задача %s · %s · %s · файлов: %d\n", formatRefLabel(ref), scopeTitle, patch.Range, patch.ChangedFiles)
	}
	if patch.Note != "" {
		_, _ = fmt.Fprintln(out, "Примечание:", patch.Note)
	}
	if patch.HiddenCount > 0 {
		_, _ = fmt.Fprintf(out, "Внимание: скрыто чувствительных путей: %d (содержимое не включено в патч).\n", patch.HiddenCount)
	}
	if patch.Truncated {
		_, _ = fmt.Fprintln(out, "Внимание: патч усечён по лимиту размера (truncated=true).")
	}
	if patch.Patch == "" {
		_, _ = fmt.Fprintln(out, "(изменений нет или все пути скрыты)")
		return 0
	}
	_, _ = fmt.Fprint(out, patch.Patch)
	if !strings.HasSuffix(patch.Patch, "\n") {
		_, _ = fmt.Fprintln(out)
	}
	return 0
}
