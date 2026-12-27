package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const requestProposalsHelp = `Usage: artelctl requests proposals [flags]
Read the plan approval status and immutable read-only research proposal history
for a request. Pass --latest or --version N to fetch a single proposal cleanly
within bounded response limits.`

const requestPlanDecisionHelp = `Usage: artelctl requests plan-decision [flags]
Owner-only: record an explicit decision (approve|revise|reject) pinned to
--expected-version of the request's current research proposal.

- approve: unlocks implementation and wakes the coordinator with the approved proposal.
- revise: records the note (required) and queues a fresh read-only research proposal.
- reject: records the note (required), terminates the request cleanly (state=rejected),
  and atomically cancels any linked open flow unit on this latest attempt (including a
  shared open flow unit linked via --flow-previous-request).`

const requestResearchRetryHelp = `Usage: artelctl requests research-retry [flags]
Owner-only: queue a fresh read-only research proposal attempt when plan approval
is in research_blocked state (for example after configuring a native research
profile or after a daemon restart).`

const requestPlanReapprovalHelp = `Usage: artelctl requests plan-reapproval [flags]
Owner-only: reopen plan approval on an approved open request when the agreed
outcome changes, queueing a fresh read-only research proposal. Fails closed with
HTTP 409 while any ACP turn, review, acceptance check, or research run is active.`

func runRequestProposals(args []string, out, errOut io.Writer) int {
	fs, c := newRequestPlanCLI("proposals", http.MethodGet, errOut)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.format, "format", outputFormatJSON, "output format (json|text)")
	var versionStr string
	var versionSet, latest bool
	fs.Func("version", "specific proposal version to read (>= 1; cannot combine with --latest)", func(value string) error {
		versionSet = true
		versionStr = value
		return nil
	})
	fs.BoolVar(&latest, "latest", false, "return only the latest proposal version (cannot combine with --version)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), requestProposalsHelp)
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
	if err := c.validateOptions("proposals", fs); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	if !validOutputFormat(c.format) {
		return resultFail(errOut, "requests", 2, "invalid --format (expected json or text)")
	}
	if versionSet && latest {
		return resultFail(errOut, "requests", 2, "cannot combine --version and --latest")
	}
	if versionSet {
		v, err := strconv.ParseInt(versionStr, 10, 64)
		if err != nil || v < 1 {
			return resultFail(errOut, "requests", 2, "positive --version required")
		}
		c.query.Set("version", strconv.FormatInt(v, 10))
	} else if latest {
		c.query.Set("latest", "true")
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
	path := "/acp/v1/requests/" + reqID + "/proposals"
	if len(c.query) > 0 {
		path += "?" + c.query.Encode()
	}
	var data json.RawMessage
	if err := client.requestPlan(http.MethodGet, path, "", nil, &data); err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	if c.format == outputFormatText {
		var list domain.RequestProposalList
		if err := decodeStrictRequestJSON(data, &list); err != nil || !validCanonicalID(list.RequestID) {
			return resultFail(errOut, "requests", 1, "invalid API response")
		}
		return printOutput(out, formatRequestProposalsText(list))
	}
	return printOutput(out, strings.TrimSpace(string(data)))
}

type ownerPlanCLIOptions struct {
	endpoint        string
	tokenPath       string
	requestID       string
	requestKey      string
	expectedVersion int64
	versionSet      bool
	decision        string
	note            string
}

func parseOwnerPlanFlags(command, help string, args []string, out io.Writer) (ownerPlanCLIOptions, bool, string) {
	var opts ownerPlanCLIOptions
	fs := flag.NewFlagSet("artelctl requests "+command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.endpoint, "endpoint", "", "local daemon URL (defaults to ARTEL_ENDPOINT or local discovery)")
	fs.StringVar(&opts.tokenPath, "token-file", "", "private owner credential (defaults to ARTEL_TOKEN_FILE or XDG owner token)")
	fs.StringVar(&opts.requestID, "request", "", "request UUID (required)")
	if command == "plan-decision" {
		fs.Func("expected-version", "required proposal version being decided (>= 1; or 0 to reject research_blocked without proposals)", func(value string) error {
			v, err := strconv.ParseInt(value, 10, 64)
			if err != nil || v < 0 {
				return errors.New("non-negative --expected-version required")
			}
			opts.expectedVersion = v
			opts.versionSet = true
			return nil
		})
		fs.StringVar(&opts.decision, "decision", "", "owner decision: approve|revise|reject (required)")
		fs.StringVar(&opts.note, "note", "", "owner note (required for revise and reject; optional for approve)")
	} else {
		noteHelp := "owner note explaining the change (required)"
		if command == "research-retry" {
			noteHelp = "optional owner guidance for the retried research attempt"
		}
		fs.StringVar(&opts.note, "note", "", noteHelp)
	}
	fs.StringVar(&opts.requestKey, "request-id", "", "idempotency UUID for safe retry")
	_ = fs.Bool("json", false, "JSON output (always enabled)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(fs.Output(), help)
		_, _ = fmt.Fprintln(fs.Output())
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
	return resolveOwnerPlanEnv(fs, opts)
}

func resolveOwnerPlanEnv(fs *flag.FlagSet, opts ownerPlanCLIOptions) (ownerPlanCLIOptions, bool, string) {
	var endpointSet, tokenSet bool
	var emptyFlag string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "endpoint":
			endpointSet = true
		case "token-file":
			tokenSet = true
		case "json", "note", "expected-version":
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
	if local.Endpoint(opts.endpoint) != nil {
		return opts, false, "invalid loopback endpoint"
	}
	if !validCanonicalID(opts.requestID) {
		return opts, false, "valid --request UUID required"
	}
	return opts, false, ""
}

func runRequestPlanDecision(args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseOwnerPlanFlags("plan-decision", requestPlanDecisionHelp, args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	if !opts.versionSet || !domain.ValidPlanDecision(opts.decision) || (opts.expectedVersion == 0 && opts.decision != domain.PlanDecisionReject) {
		return resultFail(errOut, "requests", 2, "valid --decision (approve|revise|reject) and positive --expected-version (or 0 to reject research_blocked without proposals) required")
	}
	note := strings.TrimSpace(opts.note)
	needNote := opts.decision == domain.PlanDecisionRevise || opts.decision == domain.PlanDecisionReject
	if !validResultArgumentText(note, domain.RequestPlanDecisionMaxNoteBytes, needNote) {
		return resultFail(errOut, "requests", 2, "valid UTF-8 --note within 8192 bytes required for revise/reject")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	in := store.PlanDecisionInput{
		ExpectedVersion: opts.expectedVersion,
		Decision:        opts.decision,
		Note:            note,
	}
	var receipt domain.RequestPlanDecisionResult
	raw, err := doOwnerRequestMutation(http.MethodPost, opts.endpoint, token, "/acp/v1/requests/"+opts.requestID+"/plan-decision", key, in, &receipt)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatOwnerRequestPUTError(err, key))
	}
	if receipt.Request.ID != opts.requestID || !validPlanDecisionReceiptProposal(opts, receipt.Proposal) {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), receipt.Request.ID, key)
}

func validPlanDecisionReceiptProposal(opts ownerPlanCLIOptions, prop *domain.RequestProposal) bool {
	if prop == nil {
		return opts.decision == domain.PlanDecisionReject
	}
	return opts.expectedVersion > 0 && prop.Version == opts.expectedVersion && prop.Decision == opts.decision
}

func runRequestResearchRetry(args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseOwnerPlanFlags("research-retry", requestResearchRetryHelp, args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	note := strings.TrimSpace(opts.note)
	if !validResultArgumentText(note, domain.RequestPlanDecisionMaxNoteBytes, false) {
		return resultFail(errOut, "requests", 2, "valid UTF-8 --note within 8192 bytes required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	in := store.RetryRequestResearchInput{Note: note}
	var receipt domain.Request
	raw, err := doOwnerRequestMutation(http.MethodPost, opts.endpoint, token, "/acp/v1/requests/"+opts.requestID+"/research-retry", key, in, &receipt)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatOwnerRequestPUTError(err, key))
	}
	if receipt.ID != opts.requestID {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), receipt.ID, key)
}

func runRequestPlanReapproval(args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseOwnerPlanFlags("plan-reapproval", requestPlanReapprovalHelp, args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	note := strings.TrimSpace(opts.note)
	if !validResultArgumentText(note, domain.RequestPlanDecisionMaxNoteBytes, true) {
		return resultFail(errOut, "requests", 2, "nonempty UTF-8 --note within 8192 bytes required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	in := store.ReopenPlanApprovalInput{Note: note}
	var receipt domain.Request
	raw, err := doOwnerRequestMutation(http.MethodPost, opts.endpoint, token, "/acp/v1/requests/"+opts.requestID+"/plan-reapproval", key, in, &receipt)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatOwnerRequestPUTError(err, key))
	}
	if receipt.ID != opts.requestID {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), receipt.ID, key)
}

func formatRequestProposalsText(list domain.RequestProposalList) string {
	lines := []string{
		"Request: " + sanitizeOutcomeInline(list.RequestID),
	}
	if list.PlanApproval == nil || !list.PlanApproval.Required {
		lines = append(lines, "Plan approval: not required")
	} else {
		pa := list.PlanApproval
		lines = append(lines, fmt.Sprintf("Plan approval: status=%s current_version=%d", sanitizeOutcomeInline(pa.Status), pa.CurrentProposalVersion))
		if pa.ApprovedVersion > 0 {
			lines = append(lines, fmt.Sprintf("Approved: v%d rev=%s at=%s", pa.ApprovedVersion, sanitizeOutcomeInline(pa.ApprovedBaseRevision), sanitizeOutcomeInline(pa.ApprovedAt)))
		}
		if pa.Status == domain.PlanApprovalRejected {
			if pa.RejectedVersion > 0 {
				lines = append(lines, fmt.Sprintf("Rejected: v%d at=%s reason=%s", pa.RejectedVersion, sanitizeOutcomeInline(pa.RejectedAt), sanitizeOutcomeInline(pa.RejectedReason)))
			} else {
				lines = append(lines, fmt.Sprintf("Rejected: at=%s reason=%s", sanitizeOutcomeInline(pa.RejectedAt), sanitizeOutcomeInline(pa.RejectedReason)))
			}
		}
		if pa.BlockReasonCode != "" {
			lines = append(lines, "Block reason: "+sanitizeOutcomeInline(pa.BlockReasonCode))
		}
		if pa.LastRevisionNote != "" {
			lines = append(lines, "Last revision note: "+sanitizeOutcomeInline(pa.LastRevisionNote))
		}
	}
	if len(list.Proposals) == 0 {
		lines = append(lines, "No proposals.")
		return strings.Join(lines, "\n")
	}
	for _, p := range list.Proposals {
		header := fmt.Sprintf("Proposal v%d rev=%s created_at=%s", p.Version, sanitizeOutcomeInline(p.BaseRevision), sanitizeOutcomeInline(p.CreatedAt))
		if p.Decision != "" {
			header += " decision=" + sanitizeOutcomeInline(p.Decision)
		}
		lines = append(lines, "", header)
		if p.DecisionNote != "" {
			lines = append(lines, "Decision note: "+sanitizeOutcomeInline(p.DecisionNote))
		}
		lines = append(lines, sanitizeOutcomeMultiline(p.ProposalText))
	}
	return strings.Join(lines, "\n")
}
