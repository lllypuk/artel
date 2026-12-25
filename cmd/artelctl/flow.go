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

const flowUsage = `Usage: artelctl flow <confirm|cancel|check-start|check-finish> [flags]

Owner-only flow accounting commands (never run Git, network checks, or alter agent scheduling):
  confirm       Record an explicit owner attestation that a flow unit reached delivery
  cancel        Cancel flow accounting only (does not stop request execution, lift blocks, or remove open requests from the board)
  check-start   Register the start of an external verification attempt (pre_mr|ci|other)
  check-finish  Register the end and outcome of an external verification attempt

Run "artelctl flow COMMAND --help" for command flags.`

func flowCmd(args []string, out, errOut io.Writer) int {
	if len(args) < 1 {
		return resultFail(errOut, "flow", 2, "expected confirm, cancel, check-start or check-finish")
	}
	switch args[0] {
	case "--help", "-h":
		return printOutput(out, flowUsage)
	case "confirm":
		return runFlowConfirm(args[1:], out, errOut)
	case "cancel":
		return runFlowCancel(args[1:], out, errOut)
	case "check-start":
		return runFlowCheckStart(args[1:], out, errOut)
	case "check-finish":
		return runFlowCheckFinish(args[1:], out, errOut)
	default:
		return resultFail(errOut, "flow", 2, "expected confirm, cancel, check-start or check-finish")
	}
}

type flowCommonOpts struct {
	endpoint   string
	tokenPath  string
	unitID     string
	requestKey string
}

func bindFlowCommonFlags(fs *flag.FlagSet, opts *flowCommonOpts) {
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL (defaults to ARTEL_ENDPOINT or local discovery)")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential (defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&opts.unitID, "unit", "", "flow unit UUID (required)")
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	_ = fs.Bool("json", false, "JSON output (always enabled)")
}

func parseFlowFlags(command string, fs *flag.FlagSet, args []string, common *flowCommonOpts, out io.Writer) (bool, string) {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(out)
		fs.Usage()
		return true, ""
	} else if err != nil || fs.NArg() != 0 {
		return false, "invalid options"
	}
	if strings.TrimSpace(os.Getenv("ARTEL_REQUEST_CREDENTIAL_FILE")) != "" {
		return false, "owner credential required; ARTEL_REQUEST_CREDENTIAL_FILE is not permitted for flow " + command
	}
	var endpointSet, tokenSet bool
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "endpoint":
			endpointSet = true
		case "token-file":
			tokenSet = true
		case "json":
			return
		}
		if emptyFlag == "" && f.Value.String() == "" {
			emptyFlag = f.Name
		}
	})
	if emptyFlag != "" {
		return false, "flag --" + emptyFlag + " requires a non-empty value"
	}
	if !endpointSet {
		if env := strings.TrimSpace(os.Getenv("ARTEL_ENDPOINT")); env != "" {
			common.endpoint = env
		}
	}
	if !tokenSet {
		if env := strings.TrimSpace(os.Getenv("ARTEL_TOKEN_FILE")); env != "" {
			common.tokenPath = env
		}
	}
	if local.Endpoint(common.endpoint) != nil {
		return false, "invalid loopback endpoint"
	}
	if !validCanonicalID(common.unitID) {
		return false, "valid --unit UUID required"
	}
	return false, ""
}

func runFlowConfirm(args []string, out, errOut io.Writer) int {
	var common flowCommonOpts
	var requestID, revision, deliveredAt, targetBranch, targetRev string
	fs := flag.NewFlagSet("artelctl flow confirm", flag.ContinueOnError)
	bindFlowCommonFlags(fs, &common)
	fs.StringVar(&requestID, "request", "", "latest attempt request UUID (required)")
	fs.StringVar(&revision, "revision", "", "accepted or externally closed full lowercase hex Git SHA (required)")
	fs.StringVar(&deliveredAt, "delivered-at", "", "RFC3339 timestamp of the verified delivery fact (required)")
	fs.StringVar(&targetBranch, "target-branch", "", "exact target branch name (required for target_branch boundary)")
	fs.StringVar(&targetRev, "target-revision", "", "actual Git SHA landed in target branch (required for target_branch boundary)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage: artelctl flow confirm [flags]")
		_, _ = fmt.Fprintln(w, "Owner-only: record an explicit attestation that a flow unit reached delivery (does not inspect Git or remote MR).")
		fs.PrintDefaults()
	}
	if help, errMsg := parseFlowFlags("confirm", fs, args, &common, out); help {
		return 0
	} else if errMsg != "" {
		return resultFail(errOut, "flow", 2, errMsg)
	}
	if !validCanonicalID(requestID) || !domain.ValidGitRevision(revision) || !validStatsTimestamp(deliveredAt) {
		return resultFail(errOut, "flow", 2, "valid --request UUID, full hex --revision, and RFC3339 --delivered-at required")
	}
	if targetBranch != "" && !domain.ValidDeliveryBranchName(targetBranch) {
		return resultFail(errOut, "flow", 2, "invalid --target-branch")
	}
	if targetRev != "" && !domain.ValidGitRevision(targetRev) {
		return resultFail(errOut, "flow", 2, "valid full hex --target-revision required")
	}
	key, err := resultKey(common.requestKey)
	if err != nil {
		return resultFail(errOut, "flow", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(common.tokenPath)
	if err != nil {
		return resultFail(errOut, "flow", 1, err.Error())
	}
	in := store.ConfirmFlowDeliveryInput{
		RequestID: requestID, Revision: revision, DeliveredAt: deliveredAt,
		TargetBranch: targetBranch, TargetRevision: targetRev,
	}
	var unit domain.FlowUnit
	raw, err := doOwnerFlowPOST(common.endpoint, token, "/v1/flow/"+common.unitID+"/confirm", key, in, &unit)
	if err != nil {
		return resultFail(errOut, "flow", 1, formatOwnerRequestPUTError(err, key))
	}
	if unit.ID != common.unitID || unit.Outcome != domain.FlowOutcomeDelivered {
		return resultFail(errOut, "flow", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "flow", strings.TrimSpace(string(raw)), unit.ID, key)
}

func runFlowCancel(args []string, out, errOut io.Writer) int {
	var common flowCommonOpts
	var requestID, reason string
	fs := flag.NewFlagSet("artelctl flow cancel", flag.ContinueOnError)
	bindFlowCommonFlags(fs, &common)
	fs.StringVar(&requestID, "request", "", "latest attempt request UUID (required)")
	fs.StringVar(&reason, "reason", "", "nonempty reason for cancelling flow accounting (required)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage: artelctl flow cancel [flags]")
		_, _ = fmt.Fprintln(w, "Owner-only: cancel flow accounting ONLY. Does not stop request execution, lift blocks, or remove an open request from the board/inbox.")
		fs.PrintDefaults()
	}
	if help, errMsg := parseFlowFlags("cancel", fs, args, &common, out); help {
		return 0
	} else if errMsg != "" {
		return resultFail(errOut, "flow", 2, errMsg)
	}
	reason = strings.TrimSpace(reason)
	if !validCanonicalID(requestID) || !validResultArgumentText(reason, 8192, true) {
		return resultFail(errOut, "flow", 2, "valid --request UUID and nonempty --reason required")
	}
	key, err := resultKey(common.requestKey)
	if err != nil {
		return resultFail(errOut, "flow", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(common.tokenPath)
	if err != nil {
		return resultFail(errOut, "flow", 1, err.Error())
	}
	in := store.CancelFlowUnitInput{RequestID: requestID, Reason: reason}
	var resp domain.FlowCancelResult
	raw, err := doOwnerFlowPOST(common.endpoint, token, "/v1/flow/"+common.unitID+"/cancel", key, in, &resp)
	if err != nil {
		return resultFail(errOut, "flow", 1, formatOwnerRequestPUTError(err, key))
	}
	if resp.Unit.ID != common.unitID || resp.Unit.Outcome != domain.FlowOutcomeCancelled {
		return resultFail(errOut, "flow", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "flow", strings.TrimSpace(string(raw)), resp.Unit.ID, key)
}

func runFlowCheckStart(args []string, out, errOut io.Writer) int {
	var common flowCommonOpts
	var requestID, kind, baseRev, headRev string
	var attempt int
	fs := flag.NewFlagSet("artelctl flow check-start", flag.ContinueOnError)
	bindFlowCommonFlags(fs, &common)
	fs.StringVar(&requestID, "request", "", "latest attempt request UUID (required)")
	fs.StringVar(&kind, "kind", "", "external check kind: pre_mr|ci|other (required)")
	fs.IntVar(&attempt, "attempt", 0, "positive attempt number unique per (request, kind) (required)")
	fs.StringVar(&baseRev, "base-revision", "", "full lowercase hex base Git SHA (required)")
	fs.StringVar(&headRev, "head-revision", "", "full lowercase hex head Git SHA (required)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage: artelctl flow check-start [flags]")
		_, _ = fmt.Fprintln(w, "Owner-only: register the start of an external verification check (accounting only; never runs commands or wakes agents).")
		fs.PrintDefaults()
	}
	if help, errMsg := parseFlowFlags("check-start", fs, args, &common, out); help {
		return 0
	} else if errMsg != "" {
		return resultFail(errOut, "flow", 2, errMsg)
	}
	if !validCanonicalID(requestID) || !domain.ValidFlowCheckKind(domain.FlowCheckKind(kind)) || attempt < 1 ||
		!domain.ValidGitRevision(baseRev) || !domain.ValidGitRevision(headRev) {
		return resultFail(errOut, "flow", 2, "valid --request UUID, --kind (pre_mr|ci|other), --attempt >= 1, --base-revision, and --head-revision required")
	}
	key, err := resultKey(common.requestKey)
	if err != nil {
		return resultFail(errOut, "flow", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(common.tokenPath)
	if err != nil {
		return resultFail(errOut, "flow", 1, err.Error())
	}
	in := store.StartFlowCheckInput{
		RequestID: requestID, Kind: domain.FlowCheckKind(kind), Attempt: attempt,
		BaseRevision: baseRev, HeadRevision: headRev,
	}
	var chk domain.FlowCheck
	raw, err := doOwnerFlowPOST(common.endpoint, token, "/v1/flow/"+common.unitID+"/checks", key, in, &chk)
	if err != nil {
		return resultFail(errOut, "flow", 1, formatOwnerRequestPUTError(err, key))
	}
	if !validCanonicalID(chk.ID) || chk.UnitID != common.unitID || chk.RequestID != requestID {
		return resultFail(errOut, "flow", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "flow", strings.TrimSpace(string(raw)), chk.ID, key)
}

func runFlowCheckFinish(args []string, out, errOut io.Writer) int {
	var common flowCommonOpts
	var checkID, outcome string
	fs := flag.NewFlagSet("artelctl flow check-finish", flag.ContinueOnError)
	bindFlowCommonFlags(fs, &common)
	fs.StringVar(&checkID, "check", "", "check UUID returned by check-start (required)")
	fs.StringVar(&outcome, "outcome", "", "check outcome: passed|failed|cancelled|unknown (required)")
	fs.Usage = func() {
		w := fs.Output()
		_, _ = fmt.Fprintln(w, "Usage: artelctl flow check-finish [flags]")
		_, _ = fmt.Fprintln(w, "Owner-only: record the finish time and outcome of an external verification check.")
		fs.PrintDefaults()
	}
	if help, errMsg := parseFlowFlags("check-finish", fs, args, &common, out); help {
		return 0
	} else if errMsg != "" {
		return resultFail(errOut, "flow", 2, errMsg)
	}
	if !validCanonicalID(checkID) || !domain.ValidFlowCheckOutcome(domain.FlowCheckOutcome(outcome)) {
		return resultFail(errOut, "flow", 2, "valid --check UUID and --outcome (passed|failed|cancelled|unknown) required")
	}
	key, err := resultKey(common.requestKey)
	if err != nil {
		return resultFail(errOut, "flow", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(common.tokenPath)
	if err != nil {
		return resultFail(errOut, "flow", 1, err.Error())
	}
	in := store.FinishFlowCheckInput{Outcome: domain.FlowCheckOutcome(outcome)}
	var chk domain.FlowCheck
	raw, err := doOwnerFlowPOST(common.endpoint, token, "/v1/flow/"+common.unitID+"/checks/"+checkID+"/finish", key, in, &chk)
	if err != nil {
		return resultFail(errOut, "flow", 1, formatOwnerRequestPUTError(err, key))
	}
	if chk.ID != checkID || chk.UnitID != common.unitID || chk.FinishedAt == nil {
		return resultFail(errOut, "flow", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "flow", strings.TrimSpace(string(raw)), chk.ID, key)
}

func doOwnerFlowPOST(endpoint, token, path, key string, body, out any) ([]byte, error) {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, connection.Endpoint()+path, bytes.NewReader(payload))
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
