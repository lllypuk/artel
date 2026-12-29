package tui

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
	"github.com/lllypuk/artel/internal/version"
)

const (
	DefaultCLIRefresh = 2 * time.Second
	MinCLIRefresh     = 100 * time.Millisecond
	MaxCLIRefresh     = 60 * time.Second
)

// CLIOptions holds parsed shared options for launching the embedded Kanban TUI.
type CLIOptions struct {
	AppName       string
	Endpoint      string
	TokenFile     string
	Refresh       time.Duration
	Write         bool
	StartOnKanban bool
	AppVersion    string
}

// ParseCLIArgs parses the standard TUI CLI flags (--endpoint, --token-file,
// --refresh, --write, --help/-h, --version) for both arteltui and artel.
func ParseCLIArgs(appName, versionLine, usageText string, args []string, out io.Writer) (opts CLIOptions, handled bool, code int, errMsg string) {
	if len(args) == 1 {
		switch args[0] {
		case "--help", "-h":
			_, _ = fmt.Fprintln(out, usageText)
			return opts, true, 0, ""
		case "--version":
			_, _ = fmt.Fprintln(out, versionLine)
			return opts, true, 0, ""
		}
	}

	opts = CLIOptions{
		AppName:       appName,
		Refresh:       DefaultCLIRefresh,
		StartOnKanban: true,
		AppVersion:    "v" + version.Release,
	}
	fs := flag.NewFlagSet(appName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.Endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.TokenFile, "token-file", "", "private owner credential file")
	fs.DurationVar(&opts.Refresh, "refresh", DefaultCLIRefresh, "refresh interval")
	fs.BoolVar(&opts.Write, "write", false, "enable explicit owner write mode with confirmation")

	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(out, usageText)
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
			opts.Endpoint = env
		}
	}
	if !tokenSet {
		if env := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")); env != "" {
			opts.TokenFile = env
		}
	}

	if local.Endpoint(opts.Endpoint) != nil {
		return opts, false, 2, "некорректный --endpoint (ожидается адрес 127.0.0.1 с портом)"
	}
	if opts.Refresh < MinCLIRefresh || opts.Refresh > MaxCLIRefresh {
		return opts, false, 2, "некорректный --refresh (допустимо от 100ms до 60s)"
	}
	return opts, false, 0, ""
}

// RunCLI starts the embedded Artel Kanban TUI directly in-process without
// spawning external binaries from PATH.
func RunCLI(opts CLIOptions, in, out *os.File, errOut io.Writer) int {
	return RunCLIWithDeps(opts, in, out, errOut, func(i, o *os.File) (Screen, error) {
		return OpenTerminal(i, o)
	}, local.DiscoverDaemon)
}

// RunCLIWithDeps is the testable core of RunCLI with injectable terminal and
// daemon discovery hooks.
func RunCLIWithDeps(
	opts CLIOptions,
	in, out *os.File,
	errOut io.Writer,
	openTerm func(in, out *os.File) (Screen, error),
	discover func(endpoint string) (local.DaemonConnection, error),
) int {
	prefix := opts.AppName
	if prefix == "" {
		prefix = "artel"
	}
	paths, err := local.Resolve("", opts.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, prefix+": локальные пути недоступны")
		return 1
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, prefix+": файл токена владельца недоступен или небезопасен")
		return 1
	}

	term, err := openTerm(in, out)
	if err != nil {
		_, _ = fmt.Fprintln(errOut, prefix+":", err.Error())
		return 1
	}
	defer func() {
		_ = term.Restore()
	}()
	failAfterOpen := func(msg string) int {
		_ = term.Restore()
		_, _ = fmt.Fprintln(errOut, prefix+":", msg)
		return 1
	}

	connection, err := discover(opts.Endpoint)
	if err != nil {
		return failAfterOpen(err.Error())
	}
	client, err := NewClientWithOptions(connection, token, opts.Write)
	if err != nil {
		return failAfterOpen("не удалось создать HTTP-клиент")
	}
	defer client.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	resizeCh := make(chan os.Signal, 4)
	signal.Notify(resizeCh, syscall.SIGWINCH)
	defer signal.Stop(resizeCh)

	appVer := opts.AppVersion
	if appVer == "" {
		appVer = "v" + version.Release
	}
	refresh := opts.Refresh
	if refresh <= 0 {
		refresh = DefaultCLIRefresh
	}
	keys := StartKeyReader(in)
	if err := Run(ctx, client, term, keys, resizeCh, RunConfig{
		RefreshInterval: refresh,
		WriteEnabled:    opts.Write,
		StartOnKanban:   opts.StartOnKanban,
		AppVersion:      appVer,
	}); err != nil {
		return failAfterOpen(err.Error())
	}
	return 0
}
