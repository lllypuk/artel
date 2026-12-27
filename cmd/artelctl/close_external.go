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
	if !validResultArgumentText(reason, 8192, true) || !validCanonicalID(opts.blockEventID) {
		return resultFail(errOut, "requests", 2, "nonempty UTF-8 --reason (up to 8192 bytes after trimming) and valid --block-event-id UUID required")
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
		Reason:       reason,
		Revision:     opts.revision,
		BlockEventID: opts.blockEventID,
		CancelFlow:   opts.cancelFlow,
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
			"note: flow unit %s was open at closure (awaiting_delivery); check current flow state or run 'artelctl flow confirm --unit %s --request %s ...' or 'artelctl flow cancel --unit %s --request %s --reason ...'\n",
			closure.FlowUnitID,
			closure.FlowUnitID,
			closure.RequestID,
			closure.FlowUnitID,
			closure.RequestID,
		)
	}
	return code
}

func validExternalClosureReceipt(opts externalCompletionCLIOptions, reason string, closure domain.ExternalRequestClosure) bool {
	if closure.RequestID != opts.requestID || closure.Reason != reason || closure.Revision != opts.revision ||
		closure.BlockEventID != opts.blockEventID || !validStatsTimestamp(closure.ClosedAt) {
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
