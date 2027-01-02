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

func TestRepeatClearStrategyAndMoveCauseLinkCLIFlags(t *testing.T) {
	var errOut bytes.Buffer
	fs, cli := requestFlags("review-repeat-clear", requestCommands["review-repeat-clear"], &errOut)
	if err := fs.Parse([]string{
		"--strategy", domain.RepeatClearStrategyNarrowToManualFallback,
		"--reason", "narrow to declared manual_fallback",
	}); err != nil {
		t.Fatalf("valid --strategy failed: %v", err)
	}
	if cli.body["strategy"] != domain.RepeatClearStrategyNarrowToManualFallback {
		t.Fatalf("unexpected strategy body: %+v", cli.body)
	}

	fsBad, _ := requestFlags("review-repeat-clear", requestCommands["review-repeat-clear"], &errOut)
	if err := fsBad.Parse([]string{"--strategy", "bogus_strategy"}); err == nil {
		t.Fatal("expected invalid --strategy to be rejected by CLI flag parser")
	}

	fsMove, cliMove := requestFlags("move", requestCommands["move"], &errOut)
	priorRev := uuid.NewV4().String()
	if err := fsMove.Parse([]string{
		"--state", "review",
		"--expected-version", "3",
		"--review-action", "rework",
		"--reason", "link repeated cause",
		"--prior-review-id", priorRev,
		"--prior-finding-id", "f1",
		"--cause-criterion", "confirmed_shortage_only",
		"--cause-mechanism", "serial_cardinality_tokenization",
		"--cause-effect", "ambiguous_item_classified_as_confirmed_shortage",
	}); err != nil {
		t.Fatalf("valid move cause_link flags failed: %v", err)
	}
	lnk, ok := cliMove.body["cause_link"].(map[string]any)
	if !ok || lnk["prior_review_id"] != priorRev || lnk["prior_finding_id"] != "f1" ||
		lnk["criterion"] != "confirmed_shortage_only" || lnk["mechanism"] != "serial_cardinality_tokenization" ||
		lnk["effect"] != "ambiguous_item_classified_as_confirmed_shortage" {
		t.Fatalf("unexpected cause_link body: %+v", cliMove.body)
	}
}

func TestMCPMoveForwardsCauseLinkToHTTPBody(t *testing.T) {
	priorRev := uuid.NewV4().String()
	args := map[string]json.RawMessage{
		"state":            json.RawMessage(`"review"`),
		"expected_version": json.RawMessage(`3`),
		"review_action":    json.RawMessage(`"rework"`),
		"reason":           json.RawMessage(`"fix repeated invariant"`),
		"cause_link": json.RawMessage(`{
			"prior_review_id": "` + priorRev + `",
			"prior_finding_id": "r1-f1",
			"criterion": "confirmed_shortage_only",
			"mechanism": "serial_cardinality_tokenization",
			"effect": "ambiguous_item_classified_as_confirmed_shortage"
		}`),
	}
	body, err := buildMCPPostBody("artel_move", args)
	if err != nil {
		t.Fatalf("buildMCPPostBody(artel_move) with cause_link failed: %v", err)
	}
	wire, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ReviewAction string                      `json:"review_action"`
		CauseLink    *domain.CardReworkCauseLink `json:"cause_link"`
	}
	if err := json.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.ReviewAction != domain.CardReviewActionRework || decoded.CauseLink == nil ||
		decoded.CauseLink.PriorReviewID != priorRev || decoded.CauseLink.PriorFindingID != "r1-f1" ||
		decoded.CauseLink.Criterion != "confirmed_shortage_only" || decoded.CauseLink.Mechanism != "serial_cardinality_tokenization" {
		t.Fatalf("artel_move dropped or corrupted cause_link in HTTP body: %s", string(wire))
	}

	// Null or unknown fields in cause_link must be rejected fail-closed.
	for name, bad := range map[string]string{
		"null":    `null`,
		"unknown": `{"prior_review_id":"` + priorRev + `","prior_finding_id":"r1-f1","criterion":"a_b","mechanism":"c_d","extra":"nope"}`,
	} {
		badArgs := map[string]json.RawMessage{
			"state":            json.RawMessage(`"review"`),
			"expected_version": json.RawMessage(`3`),
			"cause_link":       json.RawMessage(bad),
		}
		if _, err := buildMCPPostBody("artel_move", badArgs); err == nil {
			t.Fatalf("expected invalid cause_link (%s) to fail", name)
		}
	}
}
