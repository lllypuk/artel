package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

const requestPlanHelp = `Usage: artelctl requests plan [flags]
Read the latest (default) or a specific immutable version (--version N) of the
request's optional shared plan, together with its immediate predecessor and
deterministic diff when a predecessor exists.

When no plan versions have been recorded yet, current is null. Reading exposes
only frozen plan text and linked {card_id, depends_on} snapshots without
private fields of other cards.`

const requestSavePlanHelp = `Usage: artelctl requests save-plan [flags]
Coordinator-only command to record a new immutable version of the request's
optional shared plan while the request is in_progress and not under review.

Pass --expected-version 0 for the first plan version, then the latest saved
version. Repeat --card UUID for each linked card in this request; the server
snapshots each card's depends_on atomically. Saving a plan does not approve
cards, start development, or expand role permissions. Retry unknown outcomes
with the same --request-id and payload.`

type planAPIError struct {
	Status            int
	Code              string
	CurrentVersion    int64
	HasCurrentVersion bool
}

func (e *planAPIError) Error() string {
	if e.Status == http.StatusConflict && e.Code == "conflict" && e.HasCurrentVersion {
		return fmt.Sprintf("plan version conflict (HTTP 409; current_version=%d)", e.CurrentVersion)
	}
	return fmt.Sprintf("API rejected operation (HTTP %d)", e.Status)
}

func (c resultOwnerClient) requestPlan(method, path, key string, body, result any) error {
	response, err := c.do(method, path, key, body)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	return decodePlanResponse(response, method, key, result)
}

func decodePlanResponse(response *http.Response, method, key string, result any) error {
	if method == http.MethodPost && key != "" && response.StatusCode >= 500 && response.StatusCode <= 599 {
		return fmt.Errorf("API server error; outcome unknown; retry with --request-id %s", key)
	}
	validStatus := response.StatusCode == http.StatusOK || method == http.MethodPost && response.StatusCode == http.StatusCreated
	invalidResponse := func() error {
		if key != "" && validStatus {
			return fmt.Errorf("invalid API response; outcome unknown; retry with --request-id %s", key)
		}
		return errors.New("invalid API response")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024+1))
	if err != nil || len(data) > 4*1024*1024 {
		return invalidResponse()
	}
	if !validStatus {
		return decodePlanAPIError(response.StatusCode, data)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(result); err != nil || decoder.Decode(new(any)) != io.EOF {
		return invalidResponse()
	}
	return nil
}

func decodePlanAPIError(status int, data []byte) error {
	apiErr := &planAPIError{Status: status}
	var parsed domain.Error
	if json.Unmarshal(data, &parsed) == nil && parsed.Code == "conflict" && parsed.HasCurrentVersion && parsed.CurrentVersion >= 0 {
		apiErr.Code = parsed.Code
		apiErr.CurrentVersion = parsed.CurrentVersion
		apiErr.HasCurrentVersion = true
	}
	return apiErr
}

func newRequestPlanCLI(command, method string, errOut io.Writer) (*flag.FlagSet, *requestCLI) {
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(errOut)
	reqID := new(string)
	c := &requestCLI{
		method: method,
		ids:    map[string]*string{"request": reqID},
		body:   map[string]any{},
		query:  url.Values{},
	}
	fs.StringVar(&c.endpoint, "endpoint", "http://127.0.0.1:7331", "local daemon URL (owner mode defaults to ARTEL_ENDPOINT or http://127.0.0.1:7331)")
	fs.StringVar(&c.token, "token-file", "", "private owner credential (owner mode defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&c.agentFile, "agent-file", "", "private assignment credential (defaults to ARTEL_REQUEST_CREDENTIAL_FILE)")
	fs.StringVar(reqID, "request", "", "request identifier (defaults to assignment credential request)")
	if method == http.MethodPost {
		fs.StringVar(&c.key, "request-id", "", "idempotency UUID for this mutation")
	}
	return fs, c
}

func runRequestPlan(args []string, out, errOut io.Writer) int {
	fs, c := newRequestPlanCLI("plan", http.MethodGet, errOut)
	fs.SetOutput(io.Discard)
	var versionStr string
	var versionSet bool
	fs.Func("version", "specific plan version to read (>= 1; omit for latest)", func(value string) error {
		versionSet = true
		versionStr = value
		return nil
	})
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), requestPlanHelp)
		_, _ = fmt.Fprintln(fs.Output())
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return 0
	} else if err != nil || fs.NArg() != 0 {
		return resultFail(errOut, "requests", 2, "invalid options")
	}
	if err := c.validateOptions("plan", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	if versionSet {
		v, err := strconv.ParseInt(versionStr, 10, 64)
		if err != nil || v < 1 {
			return resultFail(errOut, "requests", 2, "positive --version required")
		}
		c.query.Set("version", strconv.FormatInt(v, 10))
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	reqID := *c.ids["request"]
	if !validCanonicalID(reqID) {
		return resultFail(errOut, "requests", 2, "invalid request identifier")
	}
	path := "/acp/v1/requests/" + reqID + "/plan"
	if len(c.query) > 0 {
		path += "?" + c.query.Encode()
	}
	var data json.RawMessage
	if err := client.requestPlan(http.MethodGet, path, "", nil, &data); err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	return printOutput(out, strings.TrimSpace(string(data)))
}

type savePlanArgs struct {
	expectedEpicVersion *int64
	expectedVersion     int64
	expectedVersionSet  bool
	text                string
	cardIDs             []string
}

func parseSavePlanFlags(args []string, out, errOut io.Writer) (*requestCLI, savePlanArgs, int) {
	fs, c := newRequestPlanCLI("save-plan", http.MethodPost, errOut)
	fs.SetOutput(io.Discard)
	var parsed savePlanArgs
	addExpectedEpicVersion(fs, func(v int64) { parsed.expectedEpicVersion = &v })
	fs.Func("expected-version", "required optimistic concurrency version (>= 0; 0 for first plan)", func(value string) error {
		v, err := strconv.ParseInt(value, 10, 64)
		if err != nil || v < 0 {
			return errors.New("non-negative --expected-version required")
		}
		parsed.expectedVersion = v
		parsed.expectedVersionSet = true
		return nil
	})
	fs.StringVar(&parsed.text, "text", "", "non-blank shared plan text (UTF-8, up to 16384 bytes)")
	fs.Func("card", "linked request card UUID (repeatable, 1..100 unique IDs)", func(value string) error {
		if !validCanonicalID(value) {
			return errors.New("invalid --card UUID")
		}
		if slices.Contains(parsed.cardIDs, value) {
			return errors.New("duplicate --card UUID")
		}
		parsed.cardIDs = append(parsed.cardIDs, value)
		return nil
	})
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), requestSavePlanHelp)
		_, _ = fmt.Fprintln(fs.Output())
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return nil, parsed, 0
	} else if err != nil || fs.NArg() != 0 {
		return nil, parsed, resultFail(errOut, "requests", 2, "invalid options")
	}
	if err := c.validateOptions("save-plan", fs); err != nil {
		return nil, parsed, resultFail(errOut, "requests", 2, err.Error())
	}
	if !parsed.expectedVersionSet {
		return nil, parsed, resultFail(errOut, "requests", 2, "--expected-version required (0 for first plan)")
	}
	if !validResultArgumentText(parsed.text, domain.RequestPlanMaxTextBytes, true) {
		return nil, parsed, resultFail(errOut, "requests", 2, "valid --text required")
	}
	if len(parsed.cardIDs) < 1 || len(parsed.cardIDs) > domain.RequestPlanMaxCards {
		return nil, parsed, resultFail(errOut, "requests", 2, "1 to 100 unique --card UUIDs required")
	}
	return c, parsed, -1
}

func runRequestSavePlan(args []string, out, errOut io.Writer) int {
	c, parsed, exitCode := parseSavePlanFlags(args, out, errOut)
	if exitCode >= 0 {
		return exitCode
	}
	client, err := c.client()
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	defer closeResultClient(client)
	reqID := *c.ids["request"]
	if !validCanonicalID(reqID) {
		return resultFail(errOut, "requests", 2, "invalid request identifier")
	}
	key, err := resultKey(c.key)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	in := store.SaveRequestPlanInput{
		ExpectedVersion:     parsed.expectedVersion,
		ExpectedEpicVersion: parsed.expectedEpicVersion,
		Text:                parsed.text,
		CardIDs:             parsed.cardIDs,
	}
	var data json.RawMessage
	if err := client.requestPlan(http.MethodPost, "/acp/v1/requests/"+reqID+"/plan", key, in, &data); err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	var plan domain.RequestPlanVersion
	if err := json.Unmarshal(data, &plan); err != nil || !validCanonicalID(plan.RequestID) || plan.RequestID != reqID || plan.Version < 1 {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	committedID := fmt.Sprintf("%s@v%d", plan.RequestID, plan.Version)
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(data)), committedID, key)
}
