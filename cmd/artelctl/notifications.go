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

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/notifications"
	"github.com/lllypuk/artel/internal/requestevents"
	"github.com/lllypuk/artel/internal/store"
)

const notificationsUsage = "artelctl notifications bind|binding|unbind|list|show|details|confirm|resolve|receive [flags]\nRun artelctl notifications COMMAND --help for its options."

type notificationsCLIOptions struct {
	endpoint         string
	tokenPath        string
	requestID        string
	projectID        string
	bindingID        string
	notificationID   string
	clientName       string
	sessionID        string
	state            string
	kind             string
	action           string
	format           string
	requestKey       string
	cursorFile       string
	receiverID       string
	agtermBin        string
	agtermSocket     string
	notifyTimeout    time.Duration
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

type notificationShowOutput struct {
	Notification      domain.RequestNotification   `json:"notification"`
	Attempts          []domain.NotificationAttempt `json:"attempts"`
	NextAttemptsAfter int                          `json:"next_attempts_after"`
	HasMoreAttempts   bool                         `json:"has_more_attempts"`
	Recovery          *notifications.RecoveryGuide `json:"recovery,omitempty"`
}

func notificationsFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "notifications", code, message)
}

func notificationsCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return notificationsFail(errOut, 2, notificationsUsage)
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" {
		return printOutput(out, notificationsUsage)
	}
	switch sub {
	case "bind":
		return runNotificationsBind(args[1:], out, errOut)
	case "binding":
		return runNotificationsBinding(args[1:], out, errOut)
	case "unbind":
		return runNotificationsUnbind(args[1:], out, errOut)
	case "list":
		return runNotificationsList(args[1:], out, errOut)
	case "show":
		return runNotificationsShow(args[1:], out, errOut)
	case "details":
		return runNotificationsDetails(args[1:], out, errOut)
	case "confirm":
		return runNotificationsConfirm(args[1:], out, errOut)
	case "resolve":
		return runNotificationsResolve(args[1:], out, errOut)
	case "receive":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runNotificationsReceive(ctx, args[1:], out, errOut)
	default:
		return notificationsFail(errOut, 2, notificationsUsage)
	}
}

func newNotificationsFlagSet(sub string, opts *notificationsCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl notifications "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "http://127.0.0.1:7331", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl notifications %s [flags]\n", sub)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseNotificationsFlags(fs *flag.FlagSet, args []string, opts *notificationsCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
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

func newOwnerNotificationClient(opts notificationsCLIOptions) (*notifications.Client, string, error) {
	paths, err := local.Resolve("", opts.tokenPath)
	if err != nil {
		return nil, "", errors.New("local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return nil, "", errors.New("owner credential unavailable or unsafe")
	}
	client, err := notifications.NewClient(opts.endpoint, token)
	if err != nil {
		return nil, "", err
	}
	return client, token, nil
}

func formatNotificationClientError(err error, retryKey string) string {
	if retryKey != "" && notifications.IsTransient(err) {
		return "local API error or unavailable; outcome unknown; retry with --request-id " + retryKey
	}
	if notifications.IsUnauthorized(err) {
		return "owner credential rejected"
	}
	if notifications.IsResetRequired(err) {
		return "notification or event cursor reset required"
	}
	if apiErr, ok := notifications.IsAPIError(err); ok {
		if apiErr.CurrentVersion > 0 {
			return fmt.Sprintf("API rejected operation (%s; HTTP %d; current_version=%d)", apiErr.Message, apiErr.Status, apiErr.CurrentVersion)
		}
		return fmt.Sprintf("API rejected operation (%s; HTTP %d)", apiErr.Message, apiErr.Status)
	}
	return err.Error()
}

func printNotificationJSON(out, errOut io.Writer, value any, committedID, key string) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return notificationsFail(errOut, 1, "unable to encode response")
	}
	if key != "" {
		return printCommittedResult(out, errOut, "notifications", string(encoded), committedID, key)
	}
	if printOutput(out, string(encoded)) != 0 {
		return 1
	}
	return 0
}

func runNotificationsBind(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("bind", &opts, "Owner-only explicit notify-only binding from a request to one full agterm session UUID.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.clientName, "client", domain.NotificationClientAgterm, "external client (agterm)")
	fs.StringVar(&opts.sessionID, "session", "", "full agterm session UUID (required; no 'active', prefix, or env fallback)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "optional CAS binding version (0 asserts none exists)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return notificationsFail(errOut, 2, "canonical --request UUID required")
	}
	canonicalSessionID, ok := domain.NormalizeNotificationSessionID(opts.sessionID)
	if !ok {
		return notificationsFail(errOut, 2, "full canonical --session UUID required")
	}
	if !domain.ValidNotificationClient(opts.clientName) {
		return notificationsFail(errOut, 2, "unsupported --client (expected agterm)")
	}
	if opts.hasExpectedVer && opts.expectedVersion < 0 {
		return notificationsFail(errOut, 2, "non-negative --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return notificationsFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	var expPtr *int64
	if opts.hasExpectedVer {
		expPtr = &opts.expectedVersion
	}
	binding, err := client.PutBinding(context.Background(), opts.requestID, key, store.PutNotificationBindingInput{
		Client:          opts.clientName,
		SessionID:       canonicalSessionID,
		ExpectedVersion: expPtr,
	})
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, key))
	}
	return printNotificationJSON(out, errOut, binding, binding.ID, key)
}

func runNotificationsBinding(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("binding", &opts, "Owner-only read of the latest notification binding for a request.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return notificationsFail(errOut, 2, "canonical --request UUID required")
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	binding, err := client.GetBinding(context.Background(), opts.requestID)
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, ""))
	}
	return printNotificationJSON(out, errOut, binding, "", "")
}

func runNotificationsUnbind(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("unbind", &opts, "Owner-only revocation of the active notification binding for a request.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "optional positive CAS binding version")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return notificationsFail(errOut, 2, "canonical --request UUID required")
	}
	if opts.hasExpectedVer && opts.expectedVersion < 1 {
		return notificationsFail(errOut, 2, "positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return notificationsFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	var expPtr *int64
	if opts.hasExpectedVer {
		expPtr = &opts.expectedVersion
	}
	binding, err := client.DeleteBinding(context.Background(), opts.requestID, key, expPtr)
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, key))
	}
	return printNotificationJSON(out, errOut, binding, binding.ID, key)
}

func validateNotificationListOptions(opts notificationsCLIOptions) error {
	if opts.requestID != "" && !validCanonicalID(opts.requestID) {
		return errors.New("invalid --request UUID")
	}
	if opts.projectID != "" && !validCanonicalID(opts.projectID) {
		return errors.New("invalid --project UUID")
	}
	if opts.bindingID != "" && !validCanonicalID(opts.bindingID) {
		return errors.New("invalid --binding UUID")
	}
	if opts.state != "" && !domain.ValidNotificationState(opts.state) {
		return errors.New("invalid --state value")
	}
	if opts.kind != "" && !domain.ValidNotificationKind(opts.kind) {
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

func runNotificationsList(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("list", &opts, "Owner-only listing of durable request notifications.")
	fs.StringVar(&opts.requestID, "request", "", "filter by request UUID")
	fs.StringVar(&opts.projectID, "project", "", "filter by project UUID")
	fs.StringVar(&opts.bindingID, "binding", "", "filter by binding UUID")
	fs.StringVar(&opts.state, "state", "", "filter by state (pending|delivering|unknown|queued|confirmed|superseded|dismissed)")
	fs.StringVar(&opts.kind, "kind", "", "filter by kind (decision_requested|work_blocked|request_completed)")
	fs.BoolVar(&opts.activeOnly, "active-only", false, "only active-binding non-obsolete notifications")
	fs.Int64Var(&opts.after, "after", 0, "sequence cursor")
	fs.IntVar(&opts.limit, "limit", 100, "maximum notifications per page (1..500)")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if err := validateNotificationListOptions(opts); err != nil {
		return notificationsFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	page, err := client.ListNotifications(context.Background(), store.NotificationQuery{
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
		return notificationsFail(errOut, 1, formatNotificationClientError(err, ""))
	}
	return printNotificationJSON(out, errOut, page, "", "")
}

func runNotificationsShow(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("show", &opts, "Owner-only inspection of one notification, a bounded page of its attempt history, and recovery guidance.")
	fs.StringVar(&opts.notificationID, "notification", "", "notification UUID (required)")
	fs.IntVar(&opts.attemptsAfter, "attempts-after", 0, "attempt sequence cursor")
	fs.IntVar(&opts.attemptsLimit, "attempts-limit", 100, "maximum attempts per page (0..500; 0 omits attempts)")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.notificationID) {
		return notificationsFail(errOut, 2, "canonical --notification UUID required")
	}
	if opts.attemptsAfter < 0 {
		return notificationsFail(errOut, 2, "non-negative --attempts-after cursor required")
	}
	if opts.attemptsLimit < 0 || opts.attemptsLimit > 500 {
		return notificationsFail(errOut, 2, "--attempts-limit must be between 0 and 500")
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	detail, err := client.GetNotificationPage(context.Background(), opts.notificationID, store.NotificationDetailQuery{
		AttemptsAfter:    opts.attemptsAfter,
		AttemptsLimit:    opts.attemptsLimit,
		HasAttemptsLimit: opts.hasAttemptsLimit,
	})
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, ""))
	}
	view := notificationShowOutput{
		Notification:      detail.Notification,
		Attempts:          detail.Attempts,
		NextAttemptsAfter: detail.NextAttemptsAfter,
		HasMoreAttempts:   detail.HasMoreAttempts,
		Recovery:          notifications.BuildRecoveryGuide(detail.Notification),
	}
	return printNotificationJSON(out, errOut, view, "", "")
}

func runNotificationsDetails(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("details", &opts, "Owner-only full inspection of one notification UUID (request state, exact question/options/recommendation, block/completion metadata, recovery guidance, and exact follow-up commands).")
	fs.StringVar(&opts.notificationID, "notification", "", "notification UUID (required)")
	fs.StringVar(&opts.format, "format", outputFormatJSON, "output format (json|text; text applies to request_completed)")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.notificationID) {
		return notificationsFail(errOut, 2, "canonical --notification UUID required")
	}
	if !validOutputFormat(opts.format) {
		return notificationsFail(errOut, 2, "invalid --format (expected json or text)")
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	details, err := notifications.FetchNotificationDetails(context.Background(), client, opts.notificationID)
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, ""))
	}
	if opts.format == outputFormatText {
		if details.Notification.Kind != domain.NotificationKindRequestCompleted {
			kind := details.Notification.Kind
			if !domain.ValidNotificationKind(kind) {
				kind = "unsupported"
			}
			return notificationsFail(errOut, 1, fmt.Sprintf("--format text is only supported for request_completed notifications (got %s); use --format json", kind))
		}
		return printOutput(out, formatRequestOutcomeText(details.Outcome))
	}
	return printNotificationJSON(out, errOut, details, "", "")
}

func runNotificationsConfirm(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("confirm", &opts, "Owner-only explicit display confirmation for a queued notification.")
	fs.StringVar(&opts.notificationID, "notification", "", "notification UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "positive notification version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.notificationID) || opts.expectedVersion < 1 {
		return notificationsFail(errOut, 2, "canonical --notification UUID and positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return notificationsFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	updated, err := client.ConfirmNotification(context.Background(), opts.notificationID, key, opts.expectedVersion)
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, key))
	}
	return printNotificationJSON(out, errOut, updated, updated.ID, key)
}

func runNotificationsResolve(args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("resolve", &opts, "Owner-only explicit recovery for delivering or unknown notifications (confirm the original receiver and notification client child have exited before fencing delivering or resolving unknown to pending).")
	fs.StringVar(&opts.notificationID, "notification", "", "notification UUID (required)")
	fs.StringVar(&opts.action, "action", "", "target resolution (unknown|pending|queued|confirmed|dismissed)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "positive notification version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.notificationID) || opts.expectedVersion < 1 {
		return notificationsFail(errOut, 2, "canonical --notification UUID and positive --expected-version required")
	}
	if !domain.ValidNotificationResolveAction(opts.action) {
		return notificationsFail(errOut, 2, "valid --action required (unknown|pending|queued|confirmed|dismissed)")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return notificationsFail(errOut, 2, err.Error())
	}
	client, _, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	updated, err := client.ResolveNotification(context.Background(), opts.notificationID, key, store.ResolveNotificationInput{
		Action:          opts.action,
		ExpectedVersion: opts.expectedVersion,
	})
	if err != nil {
		return notificationsFail(errOut, 1, formatNotificationClientError(err, key))
	}
	return printNotificationJSON(out, errOut, updated, updated.ID, key)
}

func validateSocketFlag(socket string) error {
	if socket == "" {
		return nil
	}
	if strings.ContainsRune(socket, 0) {
		return errors.New("invalid --agterm-socket path")
	}
	for i := range len(socket) {
		if socket[i] < 0x20 || socket[i] == 0x7f {
			return errors.New("invalid --agterm-socket path")
		}
	}
	return local.CheckNoSymlinks(socket)
}

func validateReceiveOptions(opts notificationsCLIOptions) error {
	if !domain.ValidNotificationClient(opts.clientName) {
		return errors.New("unsupported --client (expected agterm)")
	}
	if opts.requestID != "" && !validCanonicalID(opts.requestID) {
		return errors.New("invalid --request UUID")
	}
	if opts.projectID != "" && !validCanonicalID(opts.projectID) {
		return errors.New("invalid --project UUID")
	}
	if opts.cursorFile != "" {
		if err := local.CheckNoSymlinks(opts.cursorFile); err != nil {
			return err
		}
	}
	if !domain.ValidReceiverID(opts.receiverID) {
		return errors.New("invalid --receiver-id")
	}
	if strings.TrimSpace(opts.agtermBin) == "" || strings.ContainsRune(opts.agtermBin, 0) {
		return errors.New("valid --agterm-bin required")
	}
	if err := validateSocketFlag(opts.agtermSocket); err != nil {
		return err
	}
	if opts.notifyTimeout <= 0 {
		return errors.New("positive --notify-timeout required")
	}
	if opts.retryInterval < 100*time.Millisecond {
		return errors.New("--retry-interval must be at least 100ms")
	}
	return nil
}

func runNotificationsReceive(ctx context.Context, args []string, out, errOut io.Writer) int {
	var opts notificationsCLIOptions
	fs := newNotificationsFlagSet("receive", &opts, "Long-lived owner-only SSE + reconcile external notify-only receiver (NDJSON; passive agterm adapter).")
	fs.StringVar(&opts.clientName, "client", domain.NotificationClientAgterm, "notification client adapter (agterm)")
	fs.StringVar(&opts.requestID, "request", "", "optional request UUID filter")
	fs.StringVar(&opts.projectID, "project", "", "optional project UUID filter")
	fs.StringVar(&opts.cursorFile, "cursor-file", "", "private SSE cursor file for resume")
	fs.StringVar(&opts.receiverID, "receiver-id", "", "optional receiver label recorded on attempts")
	fs.StringVar(&opts.agtermBin, "agterm-bin", "agtermctl", "local agtermctl executable name or path")
	fs.StringVar(&opts.agtermSocket, "agterm-socket", "", "optional explicit agterm control socket path")
	fs.DurationVar(&opts.notifyTimeout, "notify-timeout", 15*time.Second, "per-invocation timeout for passive client notification")
	fs.DurationVar(&opts.retryInterval, "retry-interval", 5*time.Second, "bounded reconcile/retry interval")
	if help, msg := parseNotificationsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return notificationsFail(errOut, 2, msg)
	}
	if err := validateReceiveOptions(opts); err != nil {
		return notificationsFail(errOut, 2, err.Error())
	}

	client, token, err := newOwnerNotificationClient(opts)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	evClient, err := requestevents.NewClient(opts.endpoint, token)
	if err != nil {
		return notificationsFail(errOut, 1, err.Error())
	}
	defer evClient.Close()

	rec, err := notifications.NewReceiver(client, evClient, notifications.AgtermSender{
		Binary:  opts.agtermBin,
		Socket:  opts.agtermSocket,
		Timeout: opts.notifyTimeout,
	}, notifications.ReceiverOptions{
		Client:        opts.clientName,
		RequestID:     opts.requestID,
		ProjectID:     opts.projectID,
		CursorFile:    opts.cursorFile,
		ReceiverID:    opts.receiverID,
		RetryInterval: opts.retryInterval,
		OnEvent: func(ev notifications.ReceiverEvent) error {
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
		return notificationsFail(errOut, 1, err.Error())
	}
	if err := rec.Run(ctx); err != nil {
		if errors.Is(err, requestevents.ErrResetRequired) {
			return notificationsFail(errOut, 1, "event stream reset required (instance changed or cursor ahead of log)")
		}
		if errors.Is(err, requestevents.ErrUnauthorized) {
			return notificationsFail(errOut, 1, "owner credential rejected")
		}
		if errors.Is(err, requestevents.ErrCursorMismatch) {
			return notificationsFail(errOut, 1, "cursor file does not match receive options")
		}
		return notificationsFail(errOut, 1, formatNotificationClientError(err, ""))
	}
	return 0
}
