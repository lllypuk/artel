package main

import (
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
	in := store.CloseExternalRequestInput{Reason: reason, Revision: opts.revision, BlockEventID: opts.blockEventID}
	var closure domain.ExternalRequestClosure
	raw, err := doOwnerRequestPUT(opts.endpoint, token, "/acp/v1/requests/"+opts.requestID+"/close-external", key, in, &closure)
	if err != nil {
		return resultFail(errOut, "requests", 1, formatOwnerRequestPUTError(err, key))
	}
	if closure.RequestID != opts.requestID || closure.Reason != reason || closure.Revision != opts.revision ||
		closure.BlockEventID != opts.blockEventID || !validStatsTimestamp(closure.ClosedAt) {
		return resultFail(errOut, "requests", 1, "invalid mutation receipt; retry with --request-id "+key)
	}
	return printCommittedResult(out, errOut, "requests", strings.TrimSpace(string(raw)), closure.RequestID, key)
}
