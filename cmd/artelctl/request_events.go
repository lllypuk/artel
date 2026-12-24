package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

type requestEventCLIOptions struct {
	endpoint   string
	tokenPath  string
	requestID  string
	projectID  string
	instanceID string
	after      int64
	hasAfter   bool
	limit      int
	cursorFile string
	until      string
}

func configureRequestEventFlags(command string, opts *requestEventCLIOptions) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	fs.StringVar(&opts.requestID, "request", "", "request UUID filter")
	fs.StringVar(&opts.projectID, "project", "", "project UUID filter")
	fs.StringVar(&opts.instanceID, "instance-id", "", "database instance UUID")
	fs.Int64Var(&opts.after, "after", 0, "event sequence cursor")
	if command == "events" {
		fs.IntVar(&opts.limit, "limit", 100, "maximum events per page (1..500)")
	} else {
		fs.StringVar(&opts.cursorFile, "cursor-file", "", "private cursor file for resume")
		fs.StringVar(&opts.until, "until", "", "attention requires --request and --cursor-file and stops after decision_requested, work_blocked or request_completed")
	}
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl requests %s [flags]\n", command)
		if command == "events" {
			_, _ = fmt.Fprintln(w, "Owner-only replay of durable autonomous request events.")
		} else {
			_, _ = fmt.Fprintln(w, "Owner-only SSE subscription to autonomous request events (NDJSON).")
		}
		fs.PrintDefaults()
	}
	return fs
}

func parseRequestEventFlags(command string, args []string, out io.Writer) (requestEventCLIOptions, bool, string) {
	opts := requestEventCLIOptions{}
	fs := configureRequestEventFlags(command, &opts)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return opts, true, ""
	} else if err != nil || fs.NArg() != 0 {
		return opts, false, "invalid options"
	}
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "after" {
			opts.hasAfter = true
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return opts, false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	return opts, false, ""
}

func validateRequestEventOptions(command string, opts requestEventCLIOptions) error {
	if local.Endpoint(opts.endpoint) != nil {
		return errors.New("invalid loopback endpoint")
	}
	if opts.requestID != "" && !validCanonicalID(opts.requestID) {
		return errors.New("invalid request identifier")
	}
	if opts.projectID != "" && !validCanonicalID(opts.projectID) {
		return errors.New("invalid project identifier")
	}
	if opts.instanceID != "" && !validCanonicalID(opts.instanceID) {
		return errors.New("invalid instance identifier")
	}
	if opts.after < 0 {
		return errors.New("non-negative cursor required")
	}
	if command == "events" {
		if opts.limit < 1 || opts.limit > 500 {
			return errors.New("limit must be between 1 and 500")
		}
		return nil
	}
	return validateWatchModeOptions(opts)
}

func validateWatchModeOptions(opts requestEventCLIOptions) error {
	if opts.cursorFile != "" {
		if err := local.CheckNoSymlinks(opts.cursorFile); err != nil {
			return err
		}
	}
	if opts.until == "" {
		return nil
	}
	if opts.until != requestevents.WatchUntilAttention {
		return errors.New("invalid --until mode (expected attention)")
	}
	if opts.requestID == "" {
		return errors.New("--until attention requires --request")
	}
	if opts.cursorFile == "" {
		return errors.New("--until attention requires --cursor-file")
	}
	return nil
}

func newOwnerEventClient(opts requestEventCLIOptions) (*requestevents.Client, error) {
	paths, err := local.Resolve("", opts.tokenPath)
	if err != nil {
		return nil, errors.New("local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return nil, errors.New("owner credential unavailable or unsafe")
	}
	connection, err := discoverDaemon(opts.endpoint)
	if err != nil {
		return nil, err
	}
	return requestevents.NewClient(connection, token)
}

func formatRequestEventError(err error) string {
	switch {
	case errors.Is(err, requestevents.ErrResetRequired):
		return "event stream reset required (instance changed or cursor ahead of log)"
	case errors.Is(err, requestevents.ErrUnauthorized):
		return "owner credential rejected"
	case errors.Is(err, requestevents.ErrCursorMismatch):
		return "cursor file does not match watch options"
	default:
		return err.Error()
	}
}

func requestEventsCommand(args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseRequestEventFlags("events", args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	if err := validateRequestEventOptions("events", opts); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	client, err := newOwnerEventClient(opts)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer client.Close()

	page, err := client.FetchPage(context.Background(), store.RequestEventQuery{
		InstanceID: opts.instanceID,
		RequestID:  opts.requestID,
		ProjectID:  opts.projectID,
		After:      opts.after,
		Limit:      opts.limit,
	})
	if err != nil {
		return resultFail(errOut, "requests", 1, formatRequestEventError(err))
	}
	encoded, err := json.Marshal(page)
	if err != nil {
		return resultFail(errOut, "requests", 1, "unable to encode events response")
	}
	return printOutput(out, string(encoded))
}

func requestWatchCommand(args []string, out, errOut io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runRequestWatch(ctx, args, out, errOut)
}

func runRequestWatch(ctx context.Context, args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseRequestEventFlags("watch", args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	if err := validateRequestEventOptions("watch", opts); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	client, err := newOwnerEventClient(opts)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer client.Close()

	err = client.Watch(ctx, requestevents.WatchOptions{
		InstanceID: opts.instanceID,
		RequestID:  opts.requestID,
		ProjectID:  opts.projectID,
		After:      opts.after,
		HasAfter:   opts.hasAfter,
		CursorFile: opts.cursorFile,
		Until:      opts.until,
		OnEvent: func(ev domain.RequestEvent) error {
			line, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			// #nosec G705 -- CLI stdout NDJSON writer, never HTML.
			_, err = fmt.Fprintln(out, string(line))
			return err
		},
	})
	if err != nil {
		if opts.until == requestevents.WatchUntilAttention {
			switch err {
			case context.Canceled:
				return resultFail(errOut, "requests", 1, "watch canceled before matching event")
			case context.DeadlineExceeded:
				return resultFail(errOut, "requests", 1, "watch timed out before matching event")
			}
		}
		return resultFail(errOut, "requests", 1, formatRequestEventError(err))
	}
	return 0
}
