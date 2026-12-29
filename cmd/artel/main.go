// artel is the unified owner CLI and embedded Kanban TUI facade over the local
// arteld HTTP API. Running artel with no subcommand opens the embedded Kanban
// board directly in-process via internal/tui.RunCLI.
package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/tui"
	"github.com/lllypuk/artel/internal/version"
)

const artelUsageText = `Использование:
  artel [флаги TUI]                        Открыть встроенную доску канбана задач
  artel run [флаги] "Текст задачи"         Поставить задачу в текущем Git-репозитории
  artel status [--all] [--closed recent|all]  Краткая сводка очереди задач с номерами #N
  artel diff N [--chain]                   Показать проверенный unified patch задачи #N
  artel accept N                           Показать безопасную Git-команду слияния задачи #N (только чтение)
  artel rework N "Комментарий"             Создать follow-up от завершённой задачи #N
  artel retry N --agent ПРОФИЛЬ [флаги]    Переключить исполнителя и снять ACP-блок задачи #N
  artel --help | --version                 Справка или версия

Флаги встроенного TUI (artel без подкоманд):
  --endpoint URL       Адрес локального arteld (по умолчанию ARTEL_ENDPOINT или discovery)
  --token-file PATH    Файл токена владельца (по умолчанию ARTEL_TOKEN_FILE или XDG)
  --refresh DURATION   Период автообновления (от 100ms до 60s, по умолчанию 2s)
  --write              Явно включить режим записи владельца в TUI с подтверждением`

var (
	openArtelTerminal   = func(in, out *os.File) (tui.Screen, error) { return tui.OpenTerminal(in, out) }
	discoverArtelDaemon = local.DiscoverDaemon
)

func runArtel(args []string, in, out *os.File, errOut io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "--help", "-h":
			_, _ = fmt.Fprintln(out, artelUsageText)
			return 0
		case "--version":
			_, _ = fmt.Fprintln(out, "artel "+version.Release)
			return 0
		}
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "run":
			return runTaskCmd(args[1:], in, out, errOut)
		case "status":
			return statusCmd(args[1:], out, errOut)
		case "diff":
			return diffCmd(args[1:], out, errOut)
		case "accept":
			return acceptCmd(args[1:], out, errOut)
		case "rework":
			return reworkCmd(args[1:], out, errOut)
		case "retry":
			return retryCmd(args[1:], out, errOut)
		case "help":
			_, _ = fmt.Fprintln(out, artelUsageText)
			return 0
		default:
			_, _ = fmt.Fprintf(errOut, "artel: неизвестная команда %q (используйте --help)\n", args[0])
			return 2
		}
	}
	opts, handled, code, errMsg := tui.ParseCLIArgs("artel", "artel "+version.Release, artelUsageText, args, out)
	if handled {
		return code
	}
	if errMsg != "" {
		_, _ = fmt.Fprintln(errOut, "artel:", errMsg)
		return code
	}
	return tui.RunCLIWithDeps(opts, in, out, errOut, openArtelTerminal, discoverArtelDaemon)
}

func main() {
	os.Exit(runArtel(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
