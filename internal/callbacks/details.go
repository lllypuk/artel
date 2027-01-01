package callbacks

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// CallbackDetailsCommands provides static owner CLI commands using only
// canonical UUIDs and versions discovered via authorized detail lookup.
type CallbackDetailsCommands struct {
	ShowCallback   string `json:"show_callback"`
	AckProcessing  string `json:"ack_processing,omitempty"`
	ConfirmReply   string `json:"confirm_reply,omitempty"`
	ShowRequest    string `json:"show_request"`
	ListDecisions  string `json:"list_decisions,omitempty"`
	AnswerDecision string `json:"answer_decision,omitempty"`
	ShowReview     string `json:"show_review,omitempty"`
	RequestChannel string `json:"request_channel,omitempty"`
	ShowResult     string `json:"show_result,omitempty"`
}

// CallbackDetails aggregates full owner-only context for one callback UUID
// resolved separately from the fixed minimal service payload.
type CallbackDetails struct {
	Callback         domain.RequestCallback  `json:"callback"`
	Timing           domain.CallbackTiming   `json:"timing"`
	Request          *domain.Request         `json:"request,omitempty"`
	Decision         *domain.RequestDecision `json:"decision,omitempty"`
	Review           *domain.RequestReview   `json:"review,omitempty"`
	ReviewOmitted    bool                    `json:"review_omitted,omitempty"`
	Outcome          *domain.RequestOutcome  `json:"outcome,omitempty"`
	DeliveryBoundary string                  `json:"delivery_boundary,omitempty"`
	Recovery         *RecoveryGuide          `json:"recovery,omitempty"`
	Commands         CallbackDetailsCommands `json:"commands"`
}

// FetchCallbackDetails resolves one callback UUID into full owner-only context
// using the default production callback client registry.
func FetchCallbackDetails(ctx context.Context, client *Client, callbackID string) (CallbackDetails, error) {
	return FetchCallbackDetailsWithRegistry(ctx, client, nil, callbackID)
}

// FetchCallbackDetailsWithRegistry resolves one callback UUID into full
// owner-only context (request, decision/options/recommendation, block/review,
// outcome, timing, recovery guidance validated by clients, and exact follow-up
// CLI commands).
func FetchCallbackDetailsWithRegistry(ctx context.Context, client *Client, clients *domain.CallbackClientRegistry, callbackID string) (CallbackDetails, error) {
	var out CallbackDetails
	if client == nil {
		return out, validationError{"callback client required"}
	}
	if !isCanonicalUUID(callbackID) {
		return out, validationError{"canonical callback UUID required"}
	}
	cb, timing, err := client.GetCallbackState(ctx, callbackID)
	if err != nil {
		return out, err
	}
	out.Callback = cb
	out.Timing = timing
	out.Recovery = BuildRecoveryGuideWithRegistry(clients, cb)
	out.Commands = buildDetailsCommands(cb)

	req, err := client.GetRequest(ctx, cb.RequestID)
	if err != nil {
		if !IsNotFound(err) {
			return out, err
		}
	} else {
		out.Request = &req
	}
	if err := populateKindDetails(ctx, client, cb, &out); err != nil {
		return out, err
	}
	return out, nil
}

func cardReviewAlertCardID(sourceID, participant string) string {
	if cardID, _, ok := domain.ParseCardReviewSourceID(sourceID); ok && isCanonicalUUID(cardID) {
		return cardID
	}
	if strings.HasPrefix(sourceID, "card-review:") && isCanonicalUUID(participant) {
		return participant
	}
	return ""
}

func buildDetailsCommands(cb domain.RequestCallback) CallbackDetailsCommands {
	cmds := CallbackDetailsCommands{
		ShowCallback: fmt.Sprintf("artelctl callbacks show --callback %s", cb.ID),
		ShowRequest:  fmt.Sprintf("artelctl requests show --request %s", cb.RequestID),
	}
	switch cb.State {
	case domain.CallbackStateAccepted:
		cmds.AckProcessing = fmt.Sprintf("artelctl callbacks ack --callback %s --expected-version %d", cb.ID, cb.Version)
		cmds.ConfirmReply = fmt.Sprintf("artelctl callbacks confirm-reply --callback %s --expected-version %d", cb.ID, cb.Version+1)
	case domain.CallbackStateProcessing:
		cmds.ConfirmReply = fmt.Sprintf("artelctl callbacks confirm-reply --callback %s --expected-version %d", cb.ID, cb.Version)
	}
	switch cb.Kind {
	case domain.CallbackKindDecisionRequested:
		cmds.ListDecisions = fmt.Sprintf("artelctl requests decisions --request %s", cb.RequestID)
		cmds.AnswerDecision = fmt.Sprintf("artelctl requests answer --request %s --decision %s --choice <EXACT_OPTION_TEXT>", cb.RequestID, cb.DecisionID)
	case domain.CallbackKindWorkBlocked:
		cmds.RequestChannel = fmt.Sprintf("artelctl requests channel --request %s", cb.RequestID)
		if cb.BlockSource == domain.RequestBlockSourceReview && isCanonicalUUID(cb.ReviewID) {
			if cardID := cardReviewAlertCardID(cb.SourceID, cb.Participant); cardID != "" {
				cmds.ShowReview = fmt.Sprintf("artelctl requests review --request %s --card %s --review %s", cb.RequestID, cardID, cb.ReviewID)
			} else {
				cmds.ShowReview = fmt.Sprintf("artelctl requests review --request %s --review %s", cb.RequestID, cb.ReviewID)
			}
		}
	case domain.CallbackKindRequestCompleted:
		cmds.ShowResult = fmt.Sprintf("artelctl requests result --request %s", cb.RequestID)
	}
	return cmds
}

func populateKindDetails(ctx context.Context, client *Client, cb domain.RequestCallback, out *CallbackDetails) error {
	switch cb.Kind {
	case domain.CallbackKindDecisionRequested:
		if !isCanonicalUUID(cb.DecisionID) {
			return nil
		}
		dec, found, err := client.FindDecision(ctx, cb.RequestID, cb.DecisionID)
		if err != nil {
			return err
		}
		if found {
			out.Decision = &dec
		}
	case domain.CallbackKindWorkBlocked:
		if cb.BlockSource != domain.RequestBlockSourceReview || !isCanonicalUUID(cb.ReviewID) {
			return nil
		}
		return populateReviewDetail(ctx, client, cb, out)
	case domain.CallbackKindRequestCompleted:
		out.DeliveryBoundary = "local_git_revision_only"
		outcome, err := client.GetRequestOutcome(ctx, cb.RequestID)
		if err != nil {
			if !IsNotFound(err) {
				return err
			}
			return nil
		}
		out.Outcome = &outcome
	}
	return nil
}

func populateReviewDetail(ctx context.Context, client *Client, cb domain.RequestCallback, out *CallbackDetails) error {
	var (
		rv  domain.RequestReview
		err error
	)
	if cardID := cardReviewAlertCardID(cb.SourceID, cb.Participant); cardID != "" {
		var crv domain.CardReview
		crv, err = client.GetCardReview(ctx, cb.RequestID, cardID, cb.ReviewID)
		if err == nil {
			rv = crv.ToRequestReview()
		}
	} else {
		rv, err = client.GetRequestReview(ctx, cb.RequestID, cb.ReviewID)
	}
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			out.ReviewOmitted = true
			return nil
		}
		if !IsNotFound(err) {
			return err
		}
		return nil
	}
	out.Review = &rv
	return nil
}
