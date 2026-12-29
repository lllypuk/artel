// arteltui is a standalone Russian terminal overview for Artel. It runs in
// strictly read-only observation mode by default; passing --write explicitly
// enables confirmed owner write actions.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/tui"
	"github.com/lllypuk/artel/internal/version"
)

const (
	defaultEndpoint     = ""
	defaultRefresh      = 2 * time.Second
	minRefresh          = 100 * time.Millisecond
	maxRefresh          = 60 * time.Second
	artelReleaseVersion = version.Release
	arteltuiVersion     = "arteltui " + artelReleaseVersion
	arteltuiUsageText   = `Использование: arteltui [--endpoint URL] [--token-file PATH] [--refresh DURATION] [--write] | --help | --version

Общий TUI-обзор всех проектов одного локального arteld (открывается сразу на доске канбана задач; Esc переводит в общий обзор).
По умолчанию работает строго в режиме наблюдения (только GET-запросы).
Флаг --write явно включает режим записи владельца (подтверждённые ответы на вопросы, согласование плана и повтор исследования).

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
  i                    Открыть «Входящие» (вопросы владельцу, согласование плана, блокировки)
  f                    Открыть экран «Поток задач»
  a                    В режиме --write: ответить на вопрос или принять решение по плану с подтверждением
  Tab                  Переход между блоком внимания и лентой запросов
  Enter                Открыть вопрос/блокировку/запрос; из вопроса или блокировки перейти к запросу; из запроса открыть отчёт «Время и ревью»
  t                    Из деталей запроса открыть подробный отчёт «Время и ревью» (только чтение)
  a                    Из «Время и ревью» открыть сравнение времени и токенов агентов
  c                    Раскрыть/свернуть завершённые запросы; из «Время и ревью» открыть сравнение карточек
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
	if len(args) == 1 {
		switch args[0] {
		case "--help", "-h":
			_, _ = fmt.Fprintln(out, arteltuiUsageText)
			return opts, true, 0, ""
		case "--version":
			_, _ = fmt.Fprintln(out, arteltuiVersion)
			return opts, true, 0, ""
		}
	}

	opts = cliOptions{
		endpoint: defaultEndpoint,
		refresh:  defaultRefresh,
	}
	fs := flag.NewFlagSet("arteltui", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", defaultEndpoint, "local daemon URL")
	fs.StringVar(&opts.tokenFile, "token-file", "", "private owner credential file")
	fs.DurationVar(&opts.refresh, "refresh", defaultRefresh, "refresh interval")
	fs.BoolVar(&opts.write, "write", false, "enable explicit owner write mode with confirmation")

	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(out, arteltuiUsageText)
		return opts, true, 0, ""
	} else if err != nil || fs.NArg() != 0 {
		return opts, false, 2, "некорректные аргументы (используйте --help)"
	}

	var endpointSet, tokenSet bool
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "endpoint":
			endpointSet = true
		case "token-file":
			tokenSet = true
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return opts, false, 2, "флаг --" + emptyFlag + " требует непустое значение"
	}

	if !endpointSet {
		if env := strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")); env != "" {
			opts.endpoint = env
		}
	}
	if !tokenSet {
		if env := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")); env != "" {
			opts.tokenFile = env
		}
	}

	if local.Endpoint(opts.endpoint) != nil {
		return opts, false, 2, "некорректный --endpoint (ожидается адрес 127.0.0.1 с портом)"
	}
	if opts.refresh < minRefresh || opts.refresh > maxRefresh {
		return opts, false, 2, "некорректный --refresh (допустимо от 100ms до 60s)"
	}
	return opts, false, 0, ""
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

	paths, err := local.Resolve("", opts.tokenFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteltui: локальные пути недоступны")
		return 1
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteltui: файл токена владельца недоступен или небезопасен")
		return 1
	}

	term, err := openTUITerminal(in, out)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, "arteltui:", err.Error())
		return 1
	}
	defer func() {
		_ = term.Restore()
	}()
	failAfterOpen := func(msg string) int {
		_ = term.Restore()
		_, _ = fmt.Fprintln(errOut, "arteltui:", msg)
		return 1
	}

	connection, err := discoverTUIDaemon(opts.endpoint)
	if err != nil {
		return failAfterOpen(err.Error())
	}
	client, err := tui.NewClientWithOptions(connection, token, opts.write)
	if err != nil {
		return failAfterOpen("не удалось создать HTTP-клиент")
	}
	defer client.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	resizeCh := make(chan os.Signal, 4)
	signal.Notify(resizeCh, syscall.SIGWINCH)
	defer signal.Stop(resizeCh)

	keys := tui.StartKeyReader(in)
	if err := tui.Run(ctx, client, term, keys, resizeCh, tui.RunConfig{
		RefreshInterval: opts.refresh,
		WriteEnabled:    opts.write,
		StartOnKanban:   true,
		AppVersion:      "v" + artelReleaseVersion,
	}); err != nil {
		return failAfterOpen(err.Error())
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
