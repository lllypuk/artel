// arteltui is a standalone Russian terminal overview for Artel. It runs in
// strictly read-only observation mode by default; passing --write explicitly
// enables confirmed owner write actions.
package main

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/tui"
	"github.com/lllypuk/artel/internal/version"
)

const (
	artelReleaseVersion = version.Release
	arteltuiVersion     = "arteltui " + artelReleaseVersion
	arteltuiUsageText   = `Использование: arteltui [--endpoint URL] [--token-file PATH] [--refresh DURATION] [--write] | --help | --version

Общий TUI-обзор всех проектов одного локального arteld (открывается сразу на доске канбана задач; Esc переводит в общий обзор).
По умолчанию работает строго в режиме наблюдения (только GET-запросы).
Флаг --write явно включает режим записи владельца (подтверждённые ответы на вопросы, согласование плана, повтор исследования, follow-up для done и переключение исполнителя).

Флаги:
  --endpoint URL       Адрес локального arteld (по умолчанию ARTEL_ENDPOINT или локальная запись arteld)
  --token-file PATH    Файл токена владельца (по умолчанию ARTEL_TOKEN_FILE или XDG owner token)
  --refresh DURATION   Период автообновления от 100ms до 60s (по умолчанию 2s)
  --write              Явно включить режим записи владельца с подтверждением (по умолчанию выключен)
  --help, -h           Показать эту справку
  --version            Показать версию

Клавиши:
  ↑ / ↓, j / k         Выбор элемента или прокрутка деталей
  b / t                Открыть доску канбана задач (v — переключить Карточки / Запросы → Карточки)
  z / я                Переключить показ закрытых задач (за 7 дней / все)
  i                    Открыть «Входящие» (вопросы владельцу, согласование плана, блокировки)
  d / в                Открыть read-only unified diff выбранной задачи (c / с — local ↔ chain)
  a                    В режиме --write: ответить на вопрос, принять решение по плану или повторить исследование с подтверждением
  w / ц                В режиме --write на доске: создать follow-up для завершённой (done) задачи
  s / ы                В режиме --write на доске: переключить профиль исполнителя (switch-executor)
  Tab                  Переход между колонками канбана или между блоком внимания и лентой запросов
  Enter                Открыть вопрос/блокировку/детали запроса; из вопроса или блокировки перейти к запросу
  c                    В обзоре: раскрыть/свернуть завершённые запросы
  o                    Из деталей запроса открыть его открытый вопрос или блокировку
  Esc / Backspace      Вернуться назад с сохранением контекста
  r                    Принудительно обновить данные (в окне записи — сверка квитанции / повтор загрузки)
  ?                    Справка по клавишам (вне окна записи)
  q / Ctrl+C           Выход с восстановлением терминала (в окне записи q перехватывается; Ctrl+C выходит вне незавершённой вставки)`
)

type cliOptions struct {
	endpoint  string
	tokenFile string
	refresh   time.Duration
	write     bool
}

func parseArgs(args []string, out io.Writer) (opts cliOptions, handled bool, code int, errMsg string) {
	shared, handled, code, errMsg := tui.ParseCLIArgs("arteltui", arteltuiVersion, arteltuiUsageText, args, out)
	return cliOptions{
		endpoint:  shared.Endpoint,
		tokenFile: shared.TokenFile,
		refresh:   shared.Refresh,
		write:     shared.Write,
	}, handled, code, errMsg
}

var (
	openTUITerminal   = func(in, out *os.File) (tui.Screen, error) { return tui.OpenTerminal(in, out) }
	discoverTUIDaemon = local.DiscoverDaemon
)

func run(args []string, in, out *os.File, errOut io.Writer) int {
	opts, handled, code, errMsg := parseArgs(args, out)
	if handled {
		return code
	}
	if errMsg != "" {
		_, _ = fmt.Fprintln(errOut, "arteltui:", errMsg)
		return code
	}
	return tui.RunCLIWithDeps(tui.CLIOptions{
		AppName:       "arteltui",
		Endpoint:      opts.endpoint,
		TokenFile:     opts.tokenFile,
		Refresh:       opts.refresh,
		Write:         opts.write,
		StartOnKanban: true,
		AppVersion:    "v" + artelReleaseVersion,
	}, in, out, errOut, openTUITerminal, discoverTUIDaemon)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
