package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lllypuk/artel/internal/blockreactions"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const blockReactionsUsage = "artelctl block-reactions bind|bindings|binding|revoke|list|show|resolve|agent [flags]\nRun artelctl block-reactions COMMAND --help for its options."

type blockReactionsCLIOptions struct {
	endpoint         string
	tokenPath        string
	bindingTokenFile string
	requestID        string
	projectID        string
	bindingID        string
	reactionID       string
	recipientID      string
	status           string
	state            string
	action           string
	format           string
	requestKey       string
	cursorFile       string
	handlerID        string
	retryInterval    time.Duration
	analyzeTimeout   time.Duration
	expectedVersion  int64
	hasExpectedVer   bool
	activeOnly       bool
	after            int64
	limit            int
	attemptsAfter    int
	attemptsLimit    int
	hasAttemptsLimit bool
}

type blockReactionShowOutput struct {
	Reaction          domain.BlockReaction          `json:"reaction"`
	Attempts          []domain.BlockReactionAttempt `json:"attempts"`
	NextAttemptsAfter int                           `json:"next_attempts_after"`
	HasMoreAttempts   bool                          `json:"has_more_attempts"`
	Recovery          *blockreactions.RecoveryGuide `json:"recovery,omitempty"`
}

func blockReactionsFail(errOut io.Writer, code int, message string) int {
	return resultFail(errOut, "block-reactions", code, message)
}

func blockReactionsCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return blockReactionsFail(errOut, 2, blockReactionsUsage)
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" {
		return printOutput(out, blockReactionsUsage)
	}
	switch sub {
	case "bind":
		return runBlockReactionsBind(args[1:], out, errOut)
	case "bindings":
		return runBlockReactionsBindings(args[1:], out, errOut)
	case "binding":
		return runBlockReactionsBinding(args[1:], out, errOut)
	case "revoke":
		return runBlockReactionsRevoke(args[1:], out, errOut)
	case "list":
		return runBlockReactionsList(args[1:], out, errOut)
	case "show":
		return runBlockReactionsShow(args[1:], out, errOut)
	case "resolve":
		return runBlockReactionsResolve(args[1:], out, errOut)
	case "agent":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runBlockReactionsAgent(ctx, args[1:], out, errOut)
	default:
		return blockReactionsFail(errOut, 2, blockReactionsUsage)
	}
}

func newBlockReactionsOwnerFlagSet(sub string, opts *blockReactionsCLIOptions, usageDesc string) *flag.FlagSet {
	fs := flag.NewFlagSet("artelctl block-reactions "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintf(w, "Usage: artelctl block-reactions %s [flags]\n", sub)
		_, _ = fmt.Fprintln(w, usageDesc)
		fs.PrintDefaults()
	}
	return fs
}

func parseBlockReactionsFlags(fs *flag.FlagSet, args []string, opts *blockReactionsCLIOptions, out io.Writer) (helpShown bool, errMsg string) {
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

func newOwnerBlockReactionClient(opts blockReactionsCLIOptions) (*blockreactions.OwnerClient, string, string, error) {
	paths, err := local.Resolve("", opts.tokenPath)
	if err != nil {
		return nil, "", "", errors.New("local paths unavailable")
	}
	token, err := local.ReadToken(paths.TokenFile)
	if err != nil {
		return nil, "", "", errors.New("owner credential unavailable or unsafe")
	}
	connection, err := discoverDaemon(opts.endpoint)
	if err != nil {
		return nil, "", "", err
	}
	client, err := blockreactions.NewOwnerClient(connection, token)
	if err != nil {
		return nil, "", "", err
	}
	return client, token, paths.TokenFile, nil
}

func formatBlockReactionClientError(err error, retryKey, retryHint string) string {
	if retryKey != "" && blockreactions.IsTransient(err) {
		if retryHint != "" {
			return "local API error or unavailable; outcome unknown; retry with --request-id " + retryKey + " " + retryHint
		}
		return "local API error or unavailable; outcome unknown; retry with --request-id " + retryKey
	}
	if blockreactions.IsUnauthorized(err) {
		return "credential rejected or revoked"
	}
	if blockreactions.IsResetRequired(err) {
		return "event stream reset required (instance changed or cursor ahead of log)"
	}
	if apiErr, ok := blockreactions.IsAPIError(err); ok {
		if apiErr.CurrentVersion > 0 {
			return fmt.Sprintf("API rejected operation (%s; HTTP %d; current_version=%d)", apiErr.Message, apiErr.Status, apiErr.CurrentVersion)
		}
		return fmt.Sprintf("API rejected operation (%s; HTTP %d)", apiErr.Message, apiErr.Status)
	}
	return err.Error()
}

func printBlockReactionJSON(out, errOut io.Writer, value any, committedID, key string) int {
	encoded, err := json.Marshal(value)
	if err != nil {
		return blockReactionsFail(errOut, 1, "unable to encode response")
	}
	if key != "" {
		return printCommittedResult(out, errOut, "block-reactions", string(encoded), committedID, key)
	}
	if printOutput(out, string(encoded)) != 0 {
		return 1
	}
	return 0
}

func prepareBindingTokenFile(path, ownerTokenPath, ownerToken string, allowExisting bool) (token string, err error) {
	if err := local.CheckNoSymlinks(path); err != nil {
		return "", errors.New("valid absolute non-symlink --binding-token-file required")
	}
	if filepath.Clean(path) == filepath.Clean(ownerTokenPath) {
		return "", errors.New("--binding-token-file must not reuse the owner credential path")
	}
	token, err = local.CreateBlockReactionTokenExclusive(path)
	switch {
	case err == nil:
	case errors.Is(err, local.ErrTokenExists):
		if !allowExisting {
			return "", errors.New("--binding-token-file already exists; choose a new path or pass --request-id to retry")
		}
		token, err = local.ReadBlockReactionToken(path)
		if err != nil {
			return "", errors.New("existing --binding-token-file is unavailable, unsafe, or not a valid block-reaction credential")
		}
	default:
		return "", errors.New("unable to create private --binding-token-file")
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(ownerToken)) == 1 {
		return "", errors.New("binding credential must not match owner credential")
	}
	return token, nil
}

func runBlockReactionsBind(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("bind", &opts, "Owner-only explicit opt-in binding for one request and external block-reaction recipient; writes a separate private 0600 binding token file and sends only its SHA-256 verifier.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.recipientID, "recipient", "", "canonical external recipient identifier (required)")
	fs.StringVar(&opts.bindingTokenFile, "binding-token-file", "", "absolute private 0600 output path for the dedicated scoped binding token (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return blockReactionsFail(errOut, 2, "canonical --request UUID required")
	}
	if !domain.ValidBlockReactionRecipientID(opts.recipientID) {
		return blockReactionsFail(errOut, 2, "canonical --recipient identifier required")
	}
	if opts.bindingTokenFile == "" {
		return blockReactionsFail(errOut, 2, "absolute --binding-token-file path required")
	}
	retryProvided := opts.requestKey != ""
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return blockReactionsFail(errOut, 2, err.Error())
	}
	client, ownerToken, ownerTokenPath, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	// On a fresh bind, pre-check owner auth, request existence, and duplicate
	// active recipient before publishing any credential file on disk.
	if !retryProvided {
		existing, err := client.ListBindings(context.Background(), opts.requestID, store.BlockReactionBindingQuery{
			Status:      domain.BlockReactionBindingActive,
			RecipientID: opts.recipientID,
			Limit:       1,
		})
		if err != nil {
			return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, "", ""))
		}
		if len(existing.Bindings) > 0 {
			return blockReactionsFail(errOut, 1, "active block reaction binding already exists for recipient")
		}
	}

	bindingToken, err := prepareBindingTokenFile(opts.bindingTokenFile, ownerTokenPath, ownerToken, retryProvided)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	binding, err := client.CreateBinding(context.Background(), opts.requestID, key, store.CreateBlockReactionBindingInput{
		RecipientID:   opts.recipientID,
		TokenVerifier: local.TokenVerifier(bindingToken),
	})
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, key, "and the same --binding-token-file"))
	}
	return printBlockReactionJSON(out, errOut, binding, binding.ID, key)
}

func runBlockReactionsBindings(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("bindings", &opts, "Owner-only listing of block-reaction bindings for one request.")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.status, "status", "", "optional filter (active|revoked)")
	fs.StringVar(&opts.recipientID, "recipient", "", "optional recipient_id filter")
	fs.Int64Var(&opts.after, "after", 0, "sequence cursor")
	fs.IntVar(&opts.limit, "limit", 100, "maximum bindings per page (1..500)")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.requestID) {
		return blockReactionsFail(errOut, 2, "canonical --request UUID required")
	}
	if opts.status != "" && !domain.ValidBlockReactionBindingStatus(opts.status) {
		return blockReactionsFail(errOut, 2, "invalid --status (expected active or revoked)")
	}
	if opts.recipientID != "" && !domain.ValidBlockReactionRecipientID(opts.recipientID) {
		return blockReactionsFail(errOut, 2, "invalid --recipient identifier")
	}
	if opts.after < 0 || opts.limit < 1 || opts.limit > 500 {
		return blockReactionsFail(errOut, 2, "valid --after and --limit (1..500) required")
	}
	client, _, _, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	page, err := client.ListBindings(context.Background(), opts.requestID, store.BlockReactionBindingQuery{
		Status:      opts.status,
		RecipientID: opts.recipientID,
		After:       opts.after,
		Limit:       opts.limit,
	})
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, "", ""))
	}
	return printBlockReactionJSON(out, errOut, page, "", "")
}

func runBlockReactionsBinding(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("binding", &opts, "Owner-only inspection of one block-reaction binding by UUID.")
	fs.StringVar(&opts.bindingID, "binding", "", "binding UUID (required)")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.bindingID) {
		return blockReactionsFail(errOut, 2, "canonical --binding UUID required")
	}
	client, _, _, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	binding, err := client.GetBinding(context.Background(), opts.bindingID)
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, "", ""))
	}
	return printBlockReactionJSON(out, errOut, binding, "", "")
}

func runBlockReactionsRevoke(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("revoke", &opts, "Owner-only revocation of an active block-reaction binding; immediately blocks scoped token access and SSE.")
	fs.StringVar(&opts.bindingID, "binding", "", "binding UUID (required)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "optional positive CAS binding version")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.bindingID) {
		return blockReactionsFail(errOut, 2, "canonical --binding UUID required")
	}
	if opts.hasExpectedVer && opts.expectedVersion < 1 {
		return blockReactionsFail(errOut, 2, "positive --expected-version required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return blockReactionsFail(errOut, 2, err.Error())
	}
	client, _, _, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	var expPtr *int64
	if opts.hasExpectedVer {
		expPtr = &opts.expectedVersion
	}
	revoked, err := client.RevokeBinding(context.Background(), opts.bindingID, key, expPtr)
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, key, ""))
	}
	return printBlockReactionJSON(out, errOut, revoked, revoked.ID, key)
}

func validateBlockReactionListOptions(opts blockReactionsCLIOptions) error {
	if opts.requestID != "" && !validCanonicalID(opts.requestID) {
		return errors.New("invalid --request UUID")
	}
	if opts.projectID != "" && !validCanonicalID(opts.projectID) {
		return errors.New("invalid --project UUID")
	}
	if opts.bindingID != "" && !validCanonicalID(opts.bindingID) {
		return errors.New("invalid --binding UUID")
	}
	if opts.recipientID != "" && !domain.ValidBlockReactionRecipientID(opts.recipientID) {
		return errors.New("invalid --recipient identifier")
	}
	if opts.state != "" && !domain.ValidBlockReactionState(opts.state) {
		return errors.New("invalid --state value")
	}
	if opts.after < 0 {
		return errors.New("non-negative --after cursor required")
	}
	if opts.limit < 1 || opts.limit > 500 {
		return errors.New("--limit must be between 1 and 500")
	}
	return nil
}

func runBlockReactionsList(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("list", &opts, "Owner-only listing of block reactions and their advisory recommendations.")
	fs.StringVar(&opts.requestID, "request", "", "filter by request UUID")
	fs.StringVar(&opts.projectID, "project", "", "filter by project UUID")
	fs.StringVar(&opts.bindingID, "binding", "", "filter by binding UUID")
	fs.StringVar(&opts.recipientID, "recipient", "", "filter by recipient_id")
	fs.StringVar(&opts.state, "state", "", "filter by state (pending|received|analyzing|unknown|recommended|superseded|dismissed)")
	fs.BoolVar(&opts.activeOnly, "active-only", false, "only active-binding non-obsolete reactions")
	fs.Int64Var(&opts.after, "after", 0, "sequence cursor")
	fs.IntVar(&opts.limit, "limit", 100, "maximum reactions per page (1..500)")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if err := validateBlockReactionListOptions(opts); err != nil {
		return blockReactionsFail(errOut, 2, err.Error())
	}
	client, _, _, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	page, err := client.ListReactions(context.Background(), store.BlockReactionQuery{
		RequestID:   opts.requestID,
		ProjectID:   opts.projectID,
		BindingID:   opts.bindingID,
		RecipientID: opts.recipientID,
		State:       opts.state,
		ActiveOnly:  opts.activeOnly,
		After:       opts.after,
		Limit:       opts.limit,
	})
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, "", ""))
	}
	return printBlockReactionJSON(out, errOut, page, "", "")
}

func runBlockReactionsShow(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("show", &opts, "Owner-only inspection of one block reaction, its attempt history, advisory recommendation, and recovery guidance.")
	fs.StringVar(&opts.reactionID, "reaction", "", "reaction UUID (required)")
	fs.IntVar(&opts.attemptsAfter, "attempts-after", 0, "attempt sequence cursor")
	fs.IntVar(&opts.attemptsLimit, "attempts-limit", 100, "maximum attempts per page (0..500; 0 omits attempts)")
	fs.StringVar(&opts.format, "format", outputFormatJSON, "output format (json|text)")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.reactionID) {
		return blockReactionsFail(errOut, 2, "canonical --reaction UUID required")
	}
	if opts.attemptsAfter < 0 || opts.attemptsLimit < 0 || opts.attemptsLimit > 500 {
		return blockReactionsFail(errOut, 2, "valid --attempts-after and --attempts-limit (0..500) required")
	}
	if !validOutputFormat(opts.format) {
		return blockReactionsFail(errOut, 2, "invalid --format (expected json or text)")
	}
	client, _, _, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	detail, err := client.GetReactionPage(context.Background(), opts.reactionID, store.BlockReactionDetailQuery{
		AttemptsAfter:    opts.attemptsAfter,
		AttemptsLimit:    opts.attemptsLimit,
		HasAttemptsLimit: opts.hasAttemptsLimit,
	})
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, "", ""))
	}
	view := blockReactionShowOutput{
		Reaction:          detail.Reaction,
		Attempts:          detail.Attempts,
		NextAttemptsAfter: detail.NextAttemptsAfter,
		HasMoreAttempts:   detail.HasMoreAttempts,
		Recovery:          blockreactions.BuildRecoveryGuide(detail.Reaction),
	}
	if opts.format == outputFormatText {
		return printOutput(out, formatBlockReactionText(view))
	}
	return printBlockReactionJSON(out, errOut, view, "", "")
}

func formatBlockReactionText(view blockReactionShowOutput) string {
	r := view.Reaction
	lines := []string{
		fmt.Sprintf("Block reaction: %s (state=%s, version=%d)", sanitizeOutcomeInline(r.ID), sanitizeOutcomeInline(r.State), r.Version),
		fmt.Sprintf("Request: %s | Recipient: %s | Source: %s", sanitizeOutcomeInline(r.RequestID), sanitizeOutcomeInline(r.RecipientID), sanitizeOutcomeInline(r.BlockSource)),
	}
	if r.ReviewID != "" {
		lines = append(lines, fmt.Sprintf("Review: %s (state=%s)", sanitizeOutcomeInline(r.ReviewID), sanitizeOutcomeInline(r.ReviewState)))
	}
	if r.Participant != "" {
		lines = append(lines, fmt.Sprintf("Participant: %s", sanitizeOutcomeInline(r.Participant)))
	}
	if r.SupersededReason != "" {
		lines = append(lines, fmt.Sprintf("Superseded reason: %s", sanitizeOutcomeInline(r.SupersededReason)))
	}
	if r.ReplacementReactionID != "" {
		lines = append(lines, fmt.Sprintf("Replacement reaction: %s", sanitizeOutcomeInline(r.ReplacementReactionID)))
	}
	if r.State == domain.BlockReactionStateRecommended && r.SupersededAt != nil {
		lines = append(lines, "Block status: no longer active (recommendation preserved for history; excluded from --active-only)")
	}
	if r.UnknownReason != "" {
		lines = append(lines, fmt.Sprintf("Unknown reason: %s", sanitizeOutcomeInline(r.UnknownReason)))
	}
	if r.LastFailureReason != "" {
		lines = append(lines, fmt.Sprintf("Last failure reason: %s", sanitizeOutcomeInline(r.LastFailureReason)))
	}
	lines = append(lines, fmt.Sprintf("Attempts: %d", r.AttemptCount))

	sections := []string{strings.Join(lines, "\n")}
	if rec := r.Recommendation; rec != nil {
		recLines := []string{
			fmt.Sprintf("Classification: %s", sanitizeOutcomeInline(rec.Classification)),
			fmt.Sprintf("Cause: %s", sanitizeOutcomeMultiline(rec.CauseSummary)),
			fmt.Sprintf("Recommended action: %s", sanitizeOutcomeInline(rec.RecommendedAction)),
			fmt.Sprintf("Guidance: %s", sanitizeOutcomeMultiline(rec.ActionSummary)),
			"Advisory only: true (no request, card, review, or git state was mutated).",
		}
		if len(rec.Options) > 0 {
			recLines = append(recLines, "Options:")
			for i, opt := range rec.Options {
				recLines = append(recLines, fmt.Sprintf("  %d. %s — %s", i+1, sanitizeOutcomeInline(opt.Label), sanitizeOutcomeInline(opt.Summary)))
			}
		}
		if len(rec.EvidenceRefs) > 0 {
			cleanRefs := make([]string, 0, len(rec.EvidenceRefs))
			for _, ref := range rec.EvidenceRefs {
				if clean := sanitizeOutcomeInline(ref); clean != "" {
					cleanRefs = append(cleanRefs, clean)
				}
			}
			if len(cleanRefs) > 0 {
				recLines = append(recLines, "Evidence: "+strings.Join(cleanRefs, ", "))
			}
		}
		sections = append(sections, strings.Join(recLines, "\n"))
	} else {
		sections = append(sections, "Recommendation: none recorded yet.")
	}
	if view.Recovery != nil {
		recovLines := []string{
			"Recovery required: " + sanitizeOutcomeInline(view.Recovery.Warning),
		}
		for _, step := range view.Recovery.Steps {
			recovLines = append(recovLines, "  "+sanitizeOutcomeInline(step))
		}
		sections = append(sections, strings.Join(recovLines, "\n"))
	}
	return strings.Join(sections, "\n\n")
}

func runBlockReactionsResolve(args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := newBlockReactionsOwnerFlagSet("resolve", &opts, "Owner-only explicit recovery for analyzing or unknown block reactions (confirm the external handler exited first; --action received returns directly to received on an active binding, or supersedes an unknown binding_revoked reaction with replacement_reaction_id and creates one pending reaction on a rebound active binding for the same recipient while the block remains active).")
	fs.StringVar(&opts.reactionID, "reaction", "", "reaction UUID (required)")
	fs.StringVar(&opts.action, "action", "", "target action (unknown|received|dismissed)")
	fs.Int64Var(&opts.expectedVersion, "expected-version", 0, "positive reaction version (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for this mutation")
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if !validCanonicalID(opts.reactionID) || opts.expectedVersion < 1 {
		return blockReactionsFail(errOut, 2, "canonical --reaction UUID and positive --expected-version required")
	}
	if !domain.ValidBlockReactionResolveAction(opts.action) {
		return blockReactionsFail(errOut, 2, "valid --action required (unknown|received|dismissed)")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return blockReactionsFail(errOut, 2, err.Error())
	}
	client, _, _, err := newOwnerBlockReactionClient(opts)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	updated, err := client.ResolveReaction(context.Background(), opts.reactionID, key, store.ResolveBlockReactionInput{
		Action:          opts.action,
		ExpectedVersion: opts.expectedVersion,
	})
	if err != nil {
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, key, ""))
	}
	return printBlockReactionJSON(out, errOut, updated, updated.ID, key)
}

func validateBlockReactionAgentOptions(opts blockReactionsCLIOptions) error {
	if !validCanonicalID(opts.bindingID) {
		return errors.New("canonical --binding UUID required")
	}
	if opts.bindingTokenFile == "" {
		return errors.New("absolute --binding-token-file required")
	}
	if err := local.CheckNoSymlinks(opts.bindingTokenFile); err != nil {
		return errors.New("valid absolute non-symlink --binding-token-file required")
	}
	if opts.cursorFile != "" {
		if err := local.CheckNoSymlinks(opts.cursorFile); err != nil {
			return err
		}
	}
	if !domain.ValidBlockHandlerID(opts.handlerID) {
		return errors.New("invalid --handler-id")
	}
	if opts.retryInterval < 100*time.Millisecond {
		return errors.New("--retry-interval must be at least 100ms")
	}
	if opts.analyzeTimeout <= 0 {
		return errors.New("positive --analyze-timeout required")
	}
	return nil
}

// Inherited stdout and stderr pipes can be blocking descriptors without Go
// deadline support. Use a pollable duplicate for each write, restoring the
// shared file status flags before returning to the caller.
type agentPipeWriter struct{ file *os.File }

func boundedAgentOutput(out io.Writer) io.Writer {
	f, ok := out.(*os.File)
	if !ok {
		return out
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return out
	}
	return agentPipeWriter{file: f}
}

func (w agentPipeWriter) Write(data []byte) (int, error) {
	fd, err := unix.FcntlInt(w.file.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return 0, err
	}
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	if err != nil {
		_ = unix.Close(fd)
		return 0, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return 0, err
	}
	pipe := os.NewFile(uintptr(fd), w.file.Name())
	defer func() {
		if flags&unix.O_NONBLOCK == 0 {
			_ = unix.SetNonblock(fd, false)
		}
		_ = pipe.Close()
	}()
	if err := pipe.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return 0, err
	}
	return pipe.Write(data)
}

func runBlockReactionsAgent(ctx context.Context, args []string, out, errOut io.Writer) int {
	var opts blockReactionsCLIOptions
	fs := flag.NewFlagSet("artelctl block-reactions agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL")
	fs.StringVar(&opts.bindingID, "binding", "", "block-reaction binding UUID (required)")
	fs.StringVar(&opts.bindingTokenFile, "binding-token-file", "", "private 0600 dedicated binding credential file (required; never accepts owner credential)")
	fs.StringVar(&opts.cursorFile, "cursor-file", "", "optional private 0600 scoped SSE cursor file for resume")
	fs.StringVar(&opts.handlerID, "handler-id", "", "optional diagnostic handler label recorded on receipt/attempts")
	fs.DurationVar(&opts.retryInterval, "retry-interval", 5*time.Second, "bounded reconcile/retry interval")
	fs.DurationVar(&opts.analyzeTimeout, "analyze-timeout", 15*time.Second, "per-attempt analysis timeout")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage: artelctl block-reactions agent --binding <UUID> --binding-token-file <ABS_PATH> [optional flags]")
		_, _ = fmt.Fprintln(w, "Long-lived terminal-independent scoped block-reaction agent (NDJSON; required: --binding, --binding-token-file; optional: --endpoint, --cursor-file, --handler-id, --retry-interval, --analyze-timeout; never accepts owner credentials).")
		fs.PrintDefaults()
	}
	if help, msg := parseBlockReactionsFlags(fs, args, &opts, out); help {
		return 0
	} else if msg != "" {
		return blockReactionsFail(errOut, 2, msg)
	}
	if err := validateBlockReactionAgentOptions(opts); err != nil {
		return blockReactionsFail(errOut, 2, err.Error())
	}
	bindingToken, err := local.ReadBlockReactionToken(opts.bindingTokenFile)
	if err != nil {
		return blockReactionsFail(errOut, 1, "binding credential unavailable, unsafe, or invalid format")
	}
	connection, err := discoverDaemon(opts.endpoint)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	client, err := blockreactions.NewScopedClient(connection, opts.bindingID, bindingToken)
	if err != nil {
		return blockReactionsFail(errOut, 1, err.Error())
	}
	defer client.Close()

	out = boundedAgentOutput(out)
	errOut = boundedAgentOutput(errOut)
	agent, err := blockreactions.NewAgent(client, blockreactions.DeterministicAnalyzer{}, blockreactions.AgentOptions{
		CursorFile:     opts.cursorFile,
		HandlerID:      opts.handlerID,
		RetryInterval:  opts.retryInterval,
		AnalyzeTimeout: opts.analyzeTimeout,
		OnEvent: func(ev blockreactions.AgentEvent) error {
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
		return blockReactionsFail(errOut, 1, err.Error())
	}
	// Subscribe to SIGPIPE on an isolated channel (never part of SIGINT/SIGTERM ctx)
	// so writing NDJSON to a closed stdout pipe returns EPIPE instead of killing the
	// process before executeStartedAttempt can release a pre-analysis attempt.
	sigpipeCh := make(chan os.Signal, 1)
	signal.Notify(sigpipeCh, syscall.SIGPIPE)
	defer signal.Stop(sigpipeCh)

	if err := agent.Run(ctx); err != nil {
		if errors.Is(err, blockreactions.ErrResetRequired) {
			return blockReactionsFail(errOut, 1, "event stream reset required (instance changed or cursor ahead of log)")
		}
		if errors.Is(err, blockreactions.ErrUnauthorized) {
			return blockReactionsFail(errOut, 1, "binding credential rejected or revoked")
		}
		if errors.Is(err, blockreactions.ErrCursorMismatch) {
			return blockReactionsFail(errOut, 1, "cursor file does not match binding options")
		}
		return blockReactionsFail(errOut, 1, formatBlockReactionClientError(err, "", ""))
	}
	return 0
}
