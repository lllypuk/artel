package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
)

func runRequestCloseExternal(args []string, out, errOut io.Writer) int {
	opts, helpShown, errMsg := parseExternalCompletionFlags("close-external", args, out)
	if helpShown {
		return 0
	}
	if errMsg != "" {
		return resultFail(errOut, "requests", 2, errMsg)
	}
	if err := validateExternalCompletionOptions(opts); err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	reason := strings.TrimSpace(opts.reason)
	if !validResultArgumentText(reason, 8192, true) {
		return resultFail(errOut, "requests", 2, "nonempty UTF-8 --reason (up to 8192 bytes after trimming) required")
	}
	hasBlock := opts.blockEventID != ""
	hasReview := opts.expectedReviewID != ""
	if hasBlock == hasReview {
		return resultFail(errOut, "requests", 2, "specify exactly one of --block-event-id or --expected-review-id")
	}
	if hasBlock && !validCanonicalID(opts.blockEventID) {
		return resultFail(errOut, "requests", 2, "valid --block-event-id UUID required")
	}
	if hasReview && !validCanonicalID(opts.expectedReviewID) {
		return resultFail(errOut, "requests", 2, "valid --expected-review-id UUID required")
	}
	key, err := resultKey(opts.requestKey)
	if err != nil {
		return resultFail(errOut, "requests", 2, err.Error())
	}
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return resultFail(errOut, "requests", 1, err.Error())
	}
	in := store.CloseExternalRequestInput{
		Reason:           reason,
		Revision:         opts.revision,
		BlockEventID:     opts.blockEventID,
		ExpectedReviewID: opts.expectedReviewID,
		CancelFlow:       opts.cancelFlow,
	}
	var closure domain.ExternalRequestClosure
	raw, err := doOwnerRequestPUT(opts.endpoint, token, "/acp/v1/requests/"+opts.requestID+"/close-external", key, in, &closure)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatOwnerRequestPUTError(err, key))
	}
	if !validExternalClosureReceipt(opts, reason, closure) {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	code := printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), closure.RequestID, key)
	if code == 0 && !opts.cancelFlow && closure.FlowUnitID != "" && closure.FlowOutcomeAtClose == "open" {
		_, _ = fmt.Fprintf(
			errOut,
			"note: flow unit %s was open at closure (awaiting_delivery) for request %s; check current flow state, then run 'artelctl flow confirm --help' or 'artelctl flow cancel --help'\n",
			closure.FlowUnitID,
			closure.RequestID,
		)
	}
	return code
}

func validExternalClosureReceipt(opts externalCompletionCLIOptions, reason string, closure domain.ExternalRequestClosure) bool {
	if closure.RequestID != opts.requestID || closure.Reason != reason || closure.Revision != opts.revision ||
		closure.BlockEventID != opts.blockEventID || closure.ReviewID != opts.expectedReviewID ||
		!validStatsTimestamp(closure.ClosedAt) {
		return false
	}
	if closure.FlowUnitID == "" {
		if closure.FlowCancelled || closure.FlowOutcomeAtClose != "" || opts.cancelFlow {
			return false
		}
		return true
	}
	if !validCanonicalID(closure.FlowUnitID) {
		return false
	}
	switch closure.FlowOutcomeAtClose {
	case "open", "cancelled", "delivered":
	default:
		return false
	}
	if opts.cancelFlow {
		return closure.FlowCancelled && closure.FlowOutcomeAtClose == "cancelled"
	}
	return !closure.FlowCancelled
}
