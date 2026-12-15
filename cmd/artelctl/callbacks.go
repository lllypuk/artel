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
	"strings"
	"syscall"
	"time"

	"github.com/lllypuk/artel/internal/callbacks"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

const callbacksUsage = "artelctl callbacks bind|binding|unbind|check|receive|list|show|details|ack|confirm-reply|resolve [flags]\nRun artelctl callbacks COMMAND --help for its options."

type callbacksCLIOptions struct {
	endpoint         string
	tokenPath        string
	requestID        string
	projectID        string
	bindingID        string
	callbackID       string
	clientName       string
	conversationID   string
	state            string
	kind             string
	action           string
	format           string
	requestKey       string
	cursorFile       string
	receiverID       string
	codexSocket      string
	dispatchTimeout  time.Duration
	retryInterval    time.Duration
	expectedVersion  int64
	hasExpectedVer   bool
	activeOnly       bool
	after            int64
	limit            int
	attemptsAfter    int
	attemptsLimit    int
	hasAttemptsLimit bool
}

type callbackShowOutput struct {
	Callback          domain.RequestCallback   `json:"callback"`
	Attempts          []domain.CallbackAttempt `json:"attempts"`
	NextAttemptsAfter int                      `json:"next_attempts_after"`
	HasMoreAttempts   bool                     `json:"has_more_attempts"`
	Timing            domain.CallbackTiming    `json:"timing"`
	Recovery          *callbacks.RecoveryGuide `json:"recovery,omitempty"`
}

func callbacksFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "callbacks", code, message)
}

func callbacksCmd(args []string, out, errOut io.Writer) int {
	return callbacksCmdWithRegistry(context.Background(), args, out, errOut, callbacks.DefaultRegistry())
}

func callbacksCmdWithRegistry(ctx context.Context, args []string, out, errOut io.Writer, reg *callbacks.Registry) int {
	if reg == nil {
		reg = callbacks.DefaultRegistry()
	}
	if len(args) < 1 {
		return callbacksFail(errOut, 2, callbacksUsage)
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" {
		return printOutput(out, callbacksUsage)
	}
	switch sub {
	case "bind":
		return runCallbacksBind(args[1:], out, errOut, reg)
	case "binding":
		return runCallbacksBinding(args[1:], out, errOut)
	case "unbind":
		return runCallbacksUnbind(args[1:], out, errOut)
	case "check":
		return runCallbacksCheck(args[1:], out, errOut, reg)
	case "receive":
		runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runCallbacksReceive(runCtx, args[1:], out, errOut, reg)
	case "list":
		return runCallbacksList(args[1:], out, errOut)
	case "show":
		return runCallbacksShow(args[1:], out, errOut, reg)
	case "details":
		return runCallbacksDetails(args[1:], out, errOut, reg)
	case "ack":
		return runCallbacksAck(args[1:], out, errOut)
	case "confirm-reply":
		return runCallbacksConfirmReply(args[1:], out, errOut)
	case "resolve":
		return runCallbacksResolve(args[1:], out, errOut)
	default:
		return callbacksFail(errOut, 2, callbacksUsage)
	}
}

func newCallbacksFlagSet(sub string, opts *callbacksCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl callbacks "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	defaultEndpoint := "http://127.0.0.1:7331"
	if envEndpoint := strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")); envEndpoint != "" {
		defaultEndpoint = envEndpoint
	}
	defaultToken := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE"))
	fs.StringVar(&opts.endpoint, "endpoint", defaultEndpoint, "local daemon URL (defaults to ARTEL_ENDPOINT or http://127.0.0.1:7331)")
	fs.StringVar(&opts.tokenPath, "token-file", defaultToken, "private owner credential (defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl callbacks %s [flags]\n", sub)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseCallbacksFlags(fs *flag.FlagSet, args []string, opts *callbacksCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return true, ""
	} else if err != nil || fs.NArg() != 0 {
		return false, "invalid options"
	}
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "expected-version" {
			opts.hasExpectedVer = true
		}
		if f.Name == "attempts-limit" {
			opts.hasAttemptsLimit = true
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	if local.Endpoint(opts.endpoint) != nil {
		return false, "invalid loopback endpoint"
	}
	return false, ""
}

func newOwnerCallbackClient(opts callbacksCLIOptions) (*callbacks.Client, string, error) {
	paths, err := local.Resolve("", opts.tokenPath)
	if err != nil {
		return nil, "", errors.New("local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return nil, "", errors.New("owner credential unavailable or unsafe")
	}
	client, err := callbacks.NewClient(opts.endpoint, token)
	if err != nil {
		return nil, "", err
	}
	return client, token, nil
}

func formatCallbackClientError(err error, retryKey string) string {
	if retryKey != "" && callbacks.IsTransient(err) {
		return "local API error or unavailable; outcome unknown; retry with --request-id " + retryKey
	}
	if callbacks.IsUnauthorized(err) {
		return "owner credential rejected"
	}
	if callbacks.IsResetRequired(err) {
		return "callback or event cursor reset required"
	}
	if apiErr, ok := callbacks.IsAPIError(err); ok {
		if apiErr.CurrentVersion > 0 {
			return fmt.Sprintf("API rejected operation (%s; HTTP %d; current_version=%d)", apiErr.Message, apiErr.Status, apiErr.CurrentVersion)
		}
		return fmt.Sprintf("API rejected operation (%s; HTTP %d)", apiErr.Message, apiErr.Status)
	}
	return err.Error()
}

func printCallbackJSON(out, errOut io.Writer, value any, committedID, key string) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return callbacksFail(errOut, 1, "unable to encode response")
	}
	if key != "" {
		return printCommittedResult(out, errOut, "callbacks", string(encoded), committedID, key)
	}
	if printOutput(out, string(encoded)) != 0 {
		return 1
	}
	return 0
}

func unsupportedCallbackClientMessage(reg *callbacks.Registry) string {
	return fmt.Sprintf("unsupported --client (supported: %s)", strings.Join(reg.SupportedClients(), ", "))
}

func runCallbacksBind(args []string, out, errOut io.Writer, reg *callbacks.Registry) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("bind", &opts, "Owner-only explicit post-turn callback binding from one request to one client-validated conversation address.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.clientName, "client", domain.CallbackClientCodex, "registered callback client adapter (default codex)")
	fs.StringVar(&opts.conversationID, "conversation", "", "explicit conversation identifier validated by the selected client (canonical UUID for codex; no 'latest', 'active', or env fallback)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "optional CAS binding version (0 asserts none exists)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return callbacksFail(errOut, 2, "canonical --request UUID required")
	}
	if !reg.Supports(opts.clientName) {
		return callbacksFail(errOut, 2, unsupportedCallbackClientMessage(reg))
	}
	canonicalConv, ok := reg.NormalizeConversationID(opts.clientName, opts.conversationID)
	if !ok {
		return callbacksFail(errOut, 2, fmt.Sprintf("invalid --conversation for client %s", opts.clientName))
	}
	if opts.hasExpectedVer && opts.expectedVersion < 0 {
		return callbacksFail(errOut, 2, "non-negative --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	var expPtr *int64
	if opts.hasExpectedVer {
		expPtr = &opts.expectedVersion
	}
	binding, err := client.PutBinding(context.Background(), opts.requestID, key, store.PutCallbackBindingInput{
		Client:          opts.clientName,
		ConversationID:  canonicalConv,
		ExpectedVersion: expPtr,
	})
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, key))
	}
	return printCallbackJSON(out, errOut, binding, binding.ID, key)
}

func runCallbacksBinding(args []string, out, errOut io.Writer) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("binding", &opts, "Owner-only read of the latest callback binding for a request.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return callbacksFail(errOut, 2, "canonical --request UUID required")
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	binding, err := client.GetBinding(context.Background(), opts.requestID)
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, ""))
	}
	return printCallbackJSON(out, errOut, binding, "", "")
}

func runCallbacksUnbind(args []string, out, errOut io.Writer) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("unbind", &opts, "Owner-only revocation of the active callback binding for a request.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "optional positive CAS binding version")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return callbacksFail(errOut, 2, "canonical --request UUID required")
	}
	if opts.hasExpectedVer && opts.expectedVersion < 1 {
		return callbacksFail(errOut, 2, "positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	var expPtr *int64
	if opts.hasExpectedVer {
		expPtr = &opts.expectedVersion
	}
	binding, err := client.DeleteBinding(context.Background(), opts.requestID, key, expPtr)
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, key))
	}
	return printCallbackJSON(out, errOut, binding, binding.ID, key)
}

func runCallbacksCheck(args []string, out, errOut io.Writer, reg *callbacks.Registry) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("check", &opts, "Check client callback support at connect time (exit 0 if supported, 3 if unsupported/unavailable).")
	fs.StringVar(&opts.clientName, "client", domain.CallbackClientCodex, "registered callback client adapter (default codex)")
	fs.StringVar(&opts.requestID, "request", "", "optional request UUID to read the bound conversation from arteld")
	fs.StringVar(&opts.conversationID, "conversation", "", "explicit conversation identifier validated by the selected client (required if --request is omitted)")
	fs.StringVar(&opts.codexSocket, "codex-socket", "", "explicit local Codex App Server Unix WebSocket path (for --client codex)")
	fs.DurationVar(&opts.dispatchTimeout, "timeout", 15*time.Second, "per-check timeout")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if opts.dispatchTimeout <= 0 {
		return callbacksFail(errOut, 2, "positive --timeout required")
	}
	if !reg.Supports(opts.clientName) {
		rep := callbacks.CapabilityReport{
			Client:     opts.clientName,
			Supported:  false,
			Reason:     domain.CallbackFailureUnsupportedClient,
			Diagnostic: fmt.Sprintf("unsupported callback client (supported: %s)", strings.Join(reg.SupportedClients(), ", ")),
		}
		if printCallbackJSON(out, errOut, rep, "", "") != 0 {
			return 1
		}
		return 3
	}
	adapter, err := reg.BuildAdapter(opts.clientName, callbacks.AdapterConfig{
		CodexSocket: opts.codexSocket,
		Timeout:     opts.dispatchTimeout,
	})
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	convID, code := resolveCheckConversationID(reg, opts, out, errOut)
	if code != 0 {
		return code
	}
	rep := adapter.Check(context.Background(), convID)
	if printCallbackJSON(out, errOut, rep, "", "") != 0 {
		return 1
	}
	if !rep.Supported {
		return 3
	}
	return 0
}

func resolveCheckConversationID(reg *callbacks.Registry, opts callbacksCLIOptions, out, errOut io.Writer) (string, int) {
	if opts.conversationID != "" {
		canonicalConv, ok := reg.NormalizeConversationID(opts.clientName, opts.conversationID)
		if !ok {
			return "", callbacksFail(errOut, 2, fmt.Sprintf("invalid --conversation for client %s", opts.clientName))
		}
		return canonicalConv, 0
	}
	if !validCanonicalID(opts.requestID) {
		return "", callbacksFail(errOut, 2, "either --conversation or --request UUID is required")
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return "", callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()
	b, err := client.GetBinding(context.Background(), opts.requestID)
	if err != nil {
		return "", callbacksFail(errOut, 1, formatCallbackClientError(err, ""))
	}
	if b.Status != domain.CallbackBindingActive {
		return "", callbacksFail(errOut, 1, "callback binding for request is not active")
	}
	if b.Client != opts.clientName {
		rep := callbacks.CapabilityReport{
			Client:         opts.clientName,
			ConversationID: b.ConversationID,
			Supported:      false,
			Reason:         domain.CallbackFailureUnsupportedClient,
			Diagnostic:     fmt.Sprintf("active binding targets client %q, check requested %q", b.Client, opts.clientName),
		}
		if printCallbackJSON(out, errOut, rep, "", "") != 0 {
			return "", 1
		}
		return "", 3
	}
	if !reg.IsCanonicalConversationID(b.Client, b.ConversationID) {
		return "", callbacksFail(errOut, 1, "active callback binding has invalid conversation_id for client")
	}
	return b.ConversationID, 0
}

func validateCallbackReceiveOptions(reg *callbacks.Registry, opts callbacksCLIOptions) error {
	if !reg.Supports(opts.clientName) {
		return errors.New(unsupportedCallbackClientMessage(reg))
	}
	if !validCanonicalID(opts.requestID) {
		return errors.New("canonical --request UUID required")
	}
	if opts.cursorFile == "" {
		return errors.New("private --cursor-file path required")
	}
	if err := local.CheckNoSymlinks(opts.cursorFile); err != nil {
		return err
	}
	if !domain.ValidReceiverID(opts.receiverID) {
		return errors.New("invalid --receiver-id")
	}
	if opts.dispatchTimeout <= 0 {
		return errors.New("positive --dispatch-timeout required")
	}
	if opts.retryInterval < 100*time.Millisecond {
		return errors.New("--retry-interval must be at least 100ms")
	}
	return nil
}

func runCallbacksReceive(ctx context.Context, args []string, out, errOut io.Writer, reg *callbacks.Registry) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("receive", &opts, "Long-lived explicitly owner-enabled post-turn callback receiver (NDJSON; registered adapters via core registry).")
	fs.StringVar(&opts.clientName, "client", domain.CallbackClientCodex, "registered callback client adapter (default codex)")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.cursorFile, "cursor-file", "", "private 0600 SSE cursor file (required)")
	fs.StringVar(&opts.receiverID, "receiver-id", "", "optional receiver label recorded on attempts")
	fs.StringVar(&opts.codexSocket, "codex-socket", "", "explicit local Codex App Server Unix WebSocket path (required for --client codex)")
	fs.DurationVar(&opts.dispatchTimeout, "dispatch-timeout", 15*time.Second, "per-dispatch timeout for external client")
	fs.DurationVar(&opts.retryInterval, "retry-interval", 5*time.Second, "bounded reconcile/retry interval")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if err := validateCallbackReceiveOptions(reg, opts); err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	adapter, err := reg.BuildAdapter(opts.clientName, callbacks.AdapterConfig{
		CodexSocket: opts.codexSocket,
		Timeout:     opts.dispatchTimeout,
	})
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}

	client, token, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	evClient, err := requestevents.NewClient(opts.endpoint, token)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer evClient.Close()

	rec, err := callbacks.NewReceiver(client, evClient, adapter, callbacks.ReceiverOptions{
		Client:        opts.clientName,
		Clients:       reg.Clients(),
		RequestID:     opts.requestID,
		CursorFile:    opts.cursorFile,
		ReceiverID:    opts.receiverID,
		RetryInterval: opts.retryInterval,
		OnEvent: func(ev callbacks.ReceiverEvent) error {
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
		return callbacksFail(errOut, 1, err.Error())
	}
	if err := rec.Run(ctx); err != nil {
		if errors.Is(err, callbacks.ErrUnsupportedClient) {
			return callbacksFail(errOut, 3, err.Error())
		}
		if errors.Is(err, requestevents.ErrResetRequired) {
			return callbacksFail(errOut, 1, "event stream reset required (instance changed or cursor ahead of log)")
		}
		if errors.Is(err, requestevents.ErrUnauthorized) {
			return callbacksFail(errOut, 1, "owner credential rejected")
		}
		if errors.Is(err, requestevents.ErrCursorMismatch) {
			return callbacksFail(errOut, 1, "cursor file does not match receive options")
		}
		return callbacksFail(errOut, 1, formatCallbackClientError(err, ""))
	}
	return 0
}

func validateCallbackListOptions(opts callbacksCLIOptions) error {
	if opts.requestID != "" && !validCanonicalID(opts.requestID) {
		return errors.New("invalid --request UUID")
	}
	if opts.projectID != "" && !validCanonicalID(opts.projectID) {
		return errors.New("invalid --project UUID")
	}
	if opts.bindingID != "" && !validCanonicalID(opts.bindingID) {
		return errors.New("invalid --binding UUID")
	}
	if opts.state != "" && !domain.ValidCallbackState(opts.state) {
		return errors.New("invalid --state value")
	}
	if opts.kind != "" && !domain.ValidCallbackKind(opts.kind) {
		return errors.New("invalid --kind value")
	}
	if opts.after < 0 {
		return errors.New("non-negative --after cursor required")
	}
	if opts.limit < 1 || opts.limit > 500 {
		return errors.New("--limit must be between 1 and 500")
	}
	return nil
}

func runCallbacksList(args []string, out, errOut io.Writer) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("list", &opts, "Owner-only listing of durable request callbacks.")
	fs.StringVar(&opts.requestID, "request", "", "filter by request UUID")
	fs.StringVar(&opts.projectID, "project", "", "filter by project UUID")
	fs.StringVar(&opts.bindingID, "binding", "", "filter by binding UUID")
	fs.StringVar(&opts.state, "state", "", "filter by state (pending|dispatching|unknown|accepted|processing|replied|superseded|dismissed)")
	fs.StringVar(&opts.kind, "kind", "", "filter by kind (decision_requested|work_blocked|request_completed)")
	fs.BoolVar(&opts.activeOnly, "active-only", false, "only active-binding non-obsolete callbacks")
	fs.Int64Var(&opts.after, "after", 0, "sequence cursor")
	fs.IntVar(&opts.limit, "limit", 100, "maximum callbacks per page (1..500)")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if err := validateCallbackListOptions(opts); err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	page, err := client.ListCallbacks(context.Background(), store.CallbackQuery{
		RequestID:  opts.requestID,
		ProjectID:  opts.projectID,
		BindingID:  opts.bindingID,
		State:      opts.state,
		Kind:       opts.kind,
		ActiveOnly: opts.activeOnly,
		After:      opts.after,
		Limit:      opts.limit,
	})
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, ""))
	}
	return printCallbackJSON(out, errOut, page, "", "")
}

func runCallbacksShow(args []string, out, errOut io.Writer, reg *callbacks.Registry) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("show", &opts, "Owner-only inspection of one callback, bounded attempt history, timing intervals, and recovery guidance.")
	fs.StringVar(&opts.callbackID, "callback", "", "callback UUID (required)")
	fs.IntVar(&opts.attemptsAfter, "attempts-after", 0, "attempt sequence cursor")
	fs.IntVar(&opts.attemptsLimit, "attempts-limit", 100, "maximum attempts per page (0..500; 0 omits attempts)")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.callbackID) {
		return callbacksFail(errOut, 2, "canonical --callback UUID required")
	}
	if opts.attemptsAfter < 0 {
		return callbacksFail(errOut, 2, "non-negative --attempts-after cursor required")
	}
	if opts.attemptsLimit < 0 || opts.attemptsLimit > 500 {
		return callbacksFail(errOut, 2, "--attempts-limit must be between 0 and 500")
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	detail, err := client.GetCallbackPage(context.Background(), opts.callbackID, store.CallbackDetailQuery{
		AttemptsAfter:    opts.attemptsAfter,
		AttemptsLimit:    opts.attemptsLimit,
		HasAttemptsLimit: opts.hasAttemptsLimit,
	})
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, ""))
	}
	view := callbackShowOutput{
		Callback:          detail.Callback,
		Attempts:          detail.Attempts,
		NextAttemptsAfter: detail.NextAttemptsAfter,
		HasMoreAttempts:   detail.HasMoreAttempts,
		Timing:            detail.Timing,
		Recovery:          callbacks.BuildRecoveryGuideWithRegistry(reg.Clients(), detail.Callback),
	}
	return printCallbackJSON(out, errOut, view, "", "")
}

func runCallbacksDetails(args []string, out, errOut io.Writer, reg *callbacks.Registry) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("details", &opts, "Owner-only full details for one callback UUID (request, decision/options/recommendation, block/review, outcome, timing, and exact commands).")
	fs.StringVar(&opts.callbackID, "callback", "", "callback UUID (required)")
	fs.StringVar(&opts.format, "format", outputFormatJSON, "output format (json|text; text applies to request_completed)")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.callbackID) {
		return callbacksFail(errOut, 2, "canonical --callback UUID required")
	}
	if !validOutputFormat(opts.format) {
		return callbacksFail(errOut, 2, "invalid --format (expected json or text)")
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	details, err := callbacks.FetchCallbackDetailsWithRegistry(context.Background(), client, reg.Clients(), opts.callbackID)
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, ""))
	}
	if opts.format == outputFormatText {
		if details.Callback.Kind != domain.CallbackKindRequestCompleted {
			kind := details.Callback.Kind
			if !domain.ValidCallbackKind(kind) {
				kind = "unsupported"
			}
			return callbacksFail(errOut, 1, fmt.Sprintf("--format text is only supported for request_completed callbacks (got %s); use --format json", kind))
		}
		return printOutput(out, formatRequestOutcomeText(details.Outcome))
	}
	return printCallbackJSON(out, errOut, details, "", "")
}

func runCallbacksAck(args []string, out, errOut io.Writer) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("ack", &opts, "Explicit initiator confirmation that processing of an accepted callback started (accepted -> processing).")
	fs.StringVar(&opts.callbackID, "callback", "", "callback UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "positive callback version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.callbackID) || opts.expectedVersion < 1 {
		return callbacksFail(errOut, 2, "canonical --callback UUID and positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	updated, err := client.AckProcessing(context.Background(), opts.callbackID, key, opts.expectedVersion)
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, key))
	}
	return printCallbackJSON(out, errOut, updated, updated.ID, key)
}

func runCallbacksConfirmReply(args []string, out, errOut io.Writer) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("confirm-reply", &opts, "Explicit initiator confirmation that one concise reply was delivered in the original dialogue (processing|accepted -> replied).")
	fs.StringVar(&opts.callbackID, "callback", "", "callback UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "positive callback version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.callbackID) || opts.expectedVersion < 1 {
		return callbacksFail(errOut, 2, "canonical --callback UUID and positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	updated, err := client.ConfirmReply(context.Background(), opts.callbackID, key, opts.expectedVersion)
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, key))
	}
	return printCallbackJSON(out, errOut, updated, updated.ID, key)
}

func runCallbacksResolve(args []string, out, errOut io.Writer) int {
	var opts callbacksCLIOptions
	fs := newCallbacksFlagSet("resolve", &opts, "Owner-only explicit recovery for dispatching or unknown callbacks without blind retries.")
	fs.StringVar(&opts.callbackID, "callback", "", "callback UUID (required)")
	fs.StringVar(&opts.action, "action", "", "target resolution (unknown|pending|accepted|processing|replied|dismissed)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "positive callback version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseCallbacksFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return callbacksFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.callbackID) || opts.expectedVersion < 1 {
		return callbacksFail(errOut, 2, "canonical --callback UUID and positive --expected-version required")
	}
	if !domain.ValidCallbackResolveAction(opts.action) {
		return callbacksFail(errOut, 2, "valid --action required (unknown|pending|accepted|processing|replied|dismissed)")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return callbacksFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerCallbackClient(opts)
	if err != nil {
		return callbacksFail(errOut, 1, err.Error())
	}
	defer client.Close()

	updated, err := client.ResolveCallback(context.Background(), opts.callbackID, key, store.ResolveCallbackInput{
		Action:          opts.action,
		ExpectedVersion: opts.expectedVersion,
	})
	if err != nil {
		return callbacksFail(errOut, 1, formatCallbackClientError(err, key))
	}
	return printCallbackJSON(out, errOut, updated, updated.ID, key)
}
