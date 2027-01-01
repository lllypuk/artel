package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

// Observable failure: artelctl requests review-repeat-clear returns
// CardReviewRepeatClearResult ({cleared, stop: {stop_id}, budget}) with no
// top-level id; printReviewMutationReceipt must accept it and exit 0 instead
// of exiting 1 with "invalid mutation receipt".
func TestPrintReviewMutationReceiptHandlesRepeatClear(t *testing.T) {
	stopID := uuid.NewV4().String()
	reqKey := uuid.NewV4().String()
	payload, err := json.Marshal(domain.CardReviewRepeatClearResult{
		Cleared: true,
		Stop: domain.CardReviewRepeatStop{
			StopID: stopID,
			State:  domain.CardReviewRepeatStopCleared,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code, handled := printReviewMutationReceipt("review-repeat-clear", payload, reqKey, &out, &errOut)
	if !handled || code != 0 || errOut.Len() != 0 {
		t.Fatalf("expected handled=true code=0 empty stderr, got handled=%v code=%d stderr=%q", handled, code, errOut.String())
	}
	if !strings.Contains(out.String(), stopID) {
		t.Fatalf("stdout missing stop_id %s: %s", stopID, out.String())
	}

	// Malformed / uncleared receipt must still fail closed with retry guidance.
	out.Reset()
	errOut.Reset()
	codeBad, handledBad := printReviewMutationReceipt("review-repeat-clear", json.RawMessage(`{"cleared":false,"stop":{"stop_id":""}}`), reqKey, &out, &errOut)
	if !handledBad || codeBad != 1 || !strings.Contains(errOut.String(), reqKey) {
		t.Fatalf("expected fail-closed exit 1 with retry key, got handled=%v code=%d stderr=%q", handledBad, codeBad, errOut.String())
	}
}
