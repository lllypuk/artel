package notifications

import (
	"strings"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
)

func TestFormatNotificationSignalOpaqueAndZeroProse(t *testing.T) {
	notifID := uuid.NewV4().String()
	reqID := uuid.NewV4().String()
	projID := uuid.NewV4().String()

	for _, kind := range []string{
		domain.NotificationKindDecisionRequested,
		domain.NotificationKindWorkBlocked,
		domain.NotificationKindRequestCompleted,
	} {
		n := domain.RequestNotification{
			ID:          notifID,
			RequestID:   reqID,
			ProjectID:   projID,
			Kind:        kind,
			DecisionID:  uuid.NewV4().String(),
			Participant: "coordinator",
			Revision:    strings.Repeat("a", 40),
		}
		sig, err := FormatNotificationSignal(n)
		if err != nil {
			t.Fatalf("FormatNotificationSignal(%s): %v", kind, err)
		}
		want := "artel:" + kind + ":" + notifID
		if sig != want {
			t.Fatalf("signal=%q want=%q", sig, want)
		}
		if !IsOpaqueNotificationSignal(sig) {
			t.Fatalf("IsOpaqueNotificationSignal(%q) returned false", sig)
		}
		if strings.HasPrefix(sig, "-") || strings.Contains(sig, reqID) || strings.Contains(sig, projID) {
			t.Fatalf("opaque signal leaked unexpected data: %q", sig)
		}
	}

	for _, bad := range []domain.RequestNotification{
		{ID: "", Kind: domain.NotificationKindDecisionRequested},
		{ID: strings.ToUpper(notifID), Kind: domain.NotificationKindDecisionRequested},
		{ID: notifID, Kind: "unknown_kind"},
	} {
		if _, err := FormatNotificationSignal(bad); err == nil {
			t.Fatalf("expected FormatNotificationSignal error for %+v", bad)
		}
	}

	for _, badSig := range []string{
		"",
		"-flag",
		"Choose output format?",
		"artel:decision_requested:" + strings.ToUpper(notifID),
		"artel:decision_requested:" + notifID + ":extra",
		"artel:bogus:" + notifID,
		"other:" + domain.NotificationKindDecisionRequested + ":" + notifID,
	} {
		if IsOpaqueNotificationSignal(badSig) {
			t.Fatalf("IsOpaqueNotificationSignal unexpectedly accepted %q", badSig)
		}
	}
}
