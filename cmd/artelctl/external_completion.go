package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

type externalCompletionCLIOptions struct {
	endpoint         string
	tokenPath        string
	requestID        string
	revision         string
	assistanceSource string
	hasSource        bool
	requestKey       string
	reason           string
	blockEventID     string
	expectedReviewID string
	cancelFlow       bool
}

func runRequestExternalCompletion(args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseExternalCompletionFlags("external-completion", args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	if err := validateExternalCompletionOptions(opts); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}

	payload := store.RecordExternalCompletionInput{
		Revision: opts.revision,
	}
	expectedSource := domain.ExternalAssistanceUnknown
	if opts.hasSource {
		src := opts.assistanceSource
		payload.AssistanceSource = &src
		expectedSource = domain.ExternalAssistanceSource(src)
	}

	var record domain.ExternalCompletion
	raw, err := doOwnerRequestPUT(
		opts.endpoint,
		token,
		"/acp/v1/requests/"+opts.requestID+"/external-completion",
		key,
		payload,
		&record,
	)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatOwnerRequestPUTError(err, key))
	}
	if !validExternalCompletionRecord(opts.requestID, record) ||
		record.Claimed.Revision != opts.revision ||
		record.Claimed.AssistanceSource != expectedSource {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), record.RequestID, key)
}

func parseExternalCompletionFlags(command string, args []string, out io.Writer) (externalCompletionCLIOptions, bool, string) {
	opts := externalCompletionCLIOptions{}
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL (defaults to ARTEL_ENDPOINT or local discovery)")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential (defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	fs.StringVar(&opts.revision, "revision", "", "claimed full lowercase hex Git SHA (40 or 64 chars; syntax-checked only)")
	if command == "close-external" {
		fs.StringVar(&opts.reason, "reason", "", "owner's reason for closure (required)")
		fs.StringVar(&opts.blockEventID, "block-event-id", "", "UUID of the current work_blocked event (mutually exclusive with --expected-review-id)")
		fs.StringVar(&opts.expectedReviewID, "expected-review-id", "", "UUID of the latest non-passed review for an unblocked idle request at review round limit (mutually exclusive with --block-event-id)")
		fs.BoolVar(&opts.cancelFlow, "cancel-flow", false, "atomically cancel the linked open flow unit accounting using --reason")
	} else {
		fs.StringVar(&opts.assistanceSource, "assistance-source", "", "claimed assistance source (human|initiator_agent|unknown; defaults to unknown)")
	}
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	_ = fs.Bool("json", false, "JSON output (always enabled)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage: artelctl requests "+command+" [flags]")
		if command == "close-external" {
			_, _ = fmt.Fprintln(w, "Owner-only: close a stopped request against its recorded external completion and either a current block (--block-event-id) or exhausted review limit (--expected-review-id).")
		} else {
			_, _ = fmt.Fprintln(w, "Owner-only: record a single attestation that a request was finished outside Artel.")
			_, _ = fmt.Fprintln(w, "Does not run Git, verify publication, alter request state, lift blocks, wake agents, or change autonomy metrics.")
		}
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return opts, true, ""
	} else if err != nil || fs.NArg() != 0 {
		return opts, false, "invalid options"
	}
	if strings.TrimSpace(os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE")) != "" {
		return opts, false, "owner credential required; ARTEL_REQUEST_CREDENTIAL_FILE is not permitted for " + command
	}

	var endpointSet, tokenSet bool
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "endpoint":
			endpointSet = true
		case "token-file":
			tokenSet = true
		case "assistance-source":
			opts.hasSource = true
		case "json", "cancel-flow":
			return
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return opts, false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	if !endpointSet {
		if envEndpoint := strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")); envEndpoint != "" {
			opts.endpoint = envEndpoint
		}
	}
	if !tokenSet {
		if envToken := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")); envToken != "" {
			opts.tokenPath = envToken
		}
	}
	return opts, false, ""
}

func validateExternalCompletionOptions(opts externalCompletionCLIOptions) error {
	if local.Endpoint(opts.endpoint) != nil {
		return errors.New("invalid loopback endpoint")
	}
	if !validCanonicalID(opts.requestID) {
		return errors.New("valid --request UUID required")
	}
	if !domain.ValidGitRevision(opts.revision) {
		return errors.New("valid full lowercase hex --revision required (40 or 64 chars)")
	}
	if opts.hasSource && !domain.ValidExternalAssistanceSource(domain.ExternalAssistanceSource(opts.assistanceSource)) {
		return errors.New("invalid --assistance-source (expected human, initiator_agent, or unknown)")
	}
	return nil
}

func doOwnerRequestPUT(endpoint, token, path, key string, body, out any) ([]byte, error) {
	return doOwnerRequestMutation(http.MethodPut, endpoint, token, path, key, body, out)
}

func doOwnerRequestMutation(method, endpoint, token, path, key string, body, out any) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, errors.New("unable to encode request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), projectDefaultClientTimeout)
	defer cancel()

	connection, connectErr := discoverDaemon(endpoint)
	if connectErr != nil {
		return nil, connectErr
	}
	client := connection.HTTPClient(projectDefaultClientTimeout)
	defer client.CloseIdleConnections()
	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; proxies and redirects are disabled.
	req, err := http.NewRequestWithContext(ctx, method, connection.Endpoint()+path, bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("local API unavailable")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)

	// #nosec G704 -- Endpoint is validated as numeric IPv4 loopback; proxies and redirects are disabled.
	response, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("local API unavailable; outcome unknown; retry with --request-id %s", key)
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode >= 500 && response.StatusCode <= 599 {
		return nil, fmt.Errorf("API server error; outcome unknown; retry with --request-id %s", key)
	}
	validStatus := response.StatusCode == http.StatusOK || response.StatusCode == http.StatusCreated
	invalidResponse := func() error {
		if validStatus {
			return fmt.Errorf("invalid API response; outcome unknown; retry with --request-id %s", key)
		}
		return errors.New("invalid API response")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, projectResponseLimit+1))
	if err != nil || len(data) > projectResponseLimit {
		return nil, invalidResponse()
	}
	if !validStatus {
		return nil, decodeProjectAPIError(response.StatusCode, data)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil || dec.Decode(new(any)) != io.EOF {
		return nil, invalidResponse()
	}
	return data, nil
}

func formatOwnerRequestPUTError(err error, retryKey string) string {
	var apiErr *projectAPIError
	if !errors.As(err, &apiErr) {
		return err.Error()
	}
	switch apiErr.Status {
	case http.StatusUnauthorized:
		return "owner credential rejected (HTTP 401)"
	case http.StatusNotFound:
		return "request not found (HTTP 404)"
	case http.StatusConflict:
		if apiErr.Message != "" {
			return fmt.Sprintf("API conflict (HTTP 409): %s", sanitizeOutcomeInline(apiErr.Message))
		}
		return "API conflict (HTTP 409)"
	case http.StatusBadRequest:
		if apiErr.Message != "" {
			return fmt.Sprintf("invalid request (HTTP 400): %s", sanitizeOutcomeInline(apiErr.Message))
		}
		return "invalid request (HTTP 400)"
	default:
		if apiErr.Status >= 500 && apiErr.Status <= 599 && retryKey != "" {
			return fmt.Sprintf("API rejected operation (HTTP %d); outcome unknown; retry with --request-id %s", apiErr.Status, retryKey)
		}
		return fmt.Sprintf("API rejected operation (HTTP %d)", apiErr.Status)
	}
}

func validExternalCompletionRecord(requestID string, rec domain.ExternalCompletion) bool {
	return rec.RequestID == requestID &&
		domain.ValidGitRevision(rec.Claimed.Revision) &&
		domain.ValidExternalAssistanceSource(rec.Claimed.AssistanceSource) &&
		validStatsTimestamp(rec.Observed.RecordedAt) &&
		rec.Observed.RecordedByCredential == domain.RequestOwner
}
