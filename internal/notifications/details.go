package notifications

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// NotificationDetailsCommands provides static owner CLI commands using only
// canonical UUIDs and integer versions discovered from the opaque signal.
type NotificationDetailsCommands struct {
	ShowNotification string `json:"show_notification"`
	Confirm          string `json:"confirm,omitempty"`
	ShowRequest      string `json:"show_request"`
	ListDecisions    string `json:"list_decisions,omitempty"`
	AnswerDecision   string `json:"answer_decision,omitempty"`
	ShowReview       string `json:"show_review,omitempty"`
	RequestChannel   string `json:"request_channel,omitempty"`
	ShowResult       string `json:"show_result,omitempty"`
}

// NotificationDetails aggregates full owner-only context for one notification ID
// resolved separately from the opaque signal delivered to an external client.
type NotificationDetails struct {
	Notification     domain.RequestNotification  `json:"notification"`
	Request          *domain.Request             `json:"request,omitempty"`
	Decision         *domain.RequestDecision     `json:"decision,omitempty"`
	Review           *domain.RequestReview       `json:"review,omitempty"`
	ReviewOmitted    bool                        `json:"review_omitted,omitempty"`
	Outcome          *domain.RequestOutcome      `json:"outcome,omitempty"`
	DeliveryBoundary string                      `json:"delivery_boundary,omitempty"`
	Recovery         *RecoveryGuide              `json:"recovery,omitempty"`
	Commands         NotificationDetailsCommands `json:"commands"`
}

// FetchNotificationDetails resolves one opaque notification UUID into its owner-only
// request state, exact question/options/recommendation, block/completion metadata,
// recovery guidance, and exact follow-up CLI commands.
func FetchNotificationDetails(ctx context.Context, client *Client, notificationID string) (NotificationDetails, error) {
	var out NotificationDetails
	if client == nil {
		return out, validationError{"notification client required"}
	}
	if !isCanonicalUUID(notificationID) {
		return out, validationError{"canonical notification UUID required"}
	}
	n, err := client.GetNotificationState(ctx, notificationID)
	if err != nil {
		return out, err
	}
	out.Notification = n
	out.Recovery = BuildRecoveryGuide(n)
	out.Commands = buildDetailsCommands(n)

	req, err := client.GetRequest(ctx, n.RequestID)
	if err != nil {
		if !IsNotFound(err) {
			return out, err
		}
	} else {
		out.Request = &req
	}
	if err := populateKindDetails(ctx, client, n, &out); err != nil {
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

func buildDetailsCommands(n domain.RequestNotification) NotificationDetailsCommands {
	cmds := NotificationDetailsCommands{
		ShowNotification: fmt.Sprintf("artelctl notifications show --notification %s", n.ID),
		ShowRequest:      fmt.Sprintf("artelctl requests show --request %s", n.RequestID),
	}
	if n.State == domain.NotificationStateQueued {
		cmds.Confirm = fmt.Sprintf("artelctl notifications confirm --notification %s --expected-version %d", n.ID, n.Version)
	}
	switch n.Kind {
	case domain.NotificationKindDecisionRequested:
		cmds.ListDecisions = fmt.Sprintf("artelctl requests decisions --request %s", n.RequestID)
		cmds.AnswerDecision = fmt.Sprintf("artelctl requests answer --request %s --decision %s --choice <EXACT_OPTION_TEXT>", n.RequestID, n.DecisionID)
	case domain.NotificationKindWorkBlocked:
		cmds.RequestChannel = fmt.Sprintf("artelctl requests channel --request %s", n.RequestID)
		if n.BlockSource == domain.RequestBlockSourceReview && isCanonicalUUID(n.ReviewID) {
			if cardID := cardReviewAlertCardID(n.SourceID, n.Participant); cardID != "" {
				cmds.ShowReview = fmt.Sprintf("artelctl requests review --request %s --card %s --review %s", n.RequestID, cardID, n.ReviewID)
			} else {
				cmds.ShowReview = fmt.Sprintf("artelctl requests review --request %s --review %s", n.RequestID, n.ReviewID)
			}
		}
	case domain.NotificationKindRequestCompleted:
		cmds.ShowResult = fmt.Sprintf("artelctl requests result --request %s", n.RequestID)
	}
	return cmds
}

func populateKindDetails(ctx context.Context, client *Client, n domain.RequestNotification, out *NotificationDetails) error {
	switch n.Kind {
	case domain.NotificationKindDecisionRequested:
		if !isCanonicalUUID(n.DecisionID) {
			return nil
		}
		dec, found, err := client.FindDecision(ctx, n.RequestID, n.DecisionID)
		if err != nil {
			return err
		}
		if found {
			out.Decision = &dec
		}
	case domain.NotificationKindWorkBlocked:
		if n.BlockSource != domain.RequestBlockSourceReview || !isCanonicalUUID(n.ReviewID) {
			return nil
		}
		return populateReviewDetail(ctx, client, n, out)
	case domain.NotificationKindRequestCompleted:
		out.DeliveryBoundary = "local_git_revision_only"
		outcome, err := client.GetRequestOutcome(ctx, n.RequestID)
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

func populateReviewDetail(ctx context.Context, client *Client, n domain.RequestNotification, out *NotificationDetails) error {
	var (
		rv  domain.RequestReview
		err error
	)
	if cardID := cardReviewAlertCardID(n.SourceID, n.Participant); cardID != "" {
		var crv domain.CardReview
		crv, err = client.GetCardReview(ctx, n.RequestID, cardID, n.ReviewID)
		if err == nil {
			rv = crv.ToRequestReview()
		}
	} else {
		rv, err = client.GetRequestReview(ctx, n.RequestID, n.ReviewID)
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
