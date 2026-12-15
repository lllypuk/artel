package callbacks

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

const callbackPayloadHeader = "artel_callback_v1"

// FormatCallbackPayload builds a strictly fixed, privacy-safe service payload
// carrying only canonical identifiers and static Russian instructions to inspect
// details through the authorized CLI and confirm processing and reply.
// Zero goals, questions, options, recommendations, channel dialogue, review
// findings, summaries, paths, secrets, or permission overrides enter the payload.
func FormatCallbackPayload(cb domain.RequestCallback) (string, error) {
	if !isCanonicalUUID(cb.ID) {
		return "", errors.New("canonical callback UUID required")
	}
	if !isCanonicalUUID(cb.RequestID) {
		return "", errors.New("canonical request UUID required")
	}
	if cb.EventID != "" && !isCanonicalUUID(cb.EventID) {
		return "", errors.New("canonical event UUID required")
	}
	if !domain.ValidCallbackKind(cb.Kind) {
		return "", errors.New("valid callback kind required")
	}
	evLine := "none"
	if cb.EventID != "" {
		evLine = cb.EventID
	}
	return fmt.Sprintf(
		"%s\ncallback_id=%s\nrequest_id=%s\nevent_id=%s\nkind=%s\naction=Прочитай состояние и детали через авторизованный CLI (artelctl callbacks details --callback %s). Если статус dispatching, дождись перехода в accepted. Подтверди обработку только из accepted (artelctl callbacks ack --callback %s --expected-version <VER>). Публикуй один краткий ответ на русском в этом диалоге (при выборе укажи варианты и рекомендацию) только после успешного собственного ack; при дубле, конфликте или статусе unknown/processing/replied повторно не отвечай. После ответа подтверди его (artelctl callbacks confirm-reply --callback %s --expected-version <NEXT_VER>).",
		callbackPayloadHeader,
		cb.ID,
		cb.RequestID,
		evLine,
		cb.Kind,
		cb.ID,
		cb.ID,
		cb.ID,
	), nil
}

// IsFixedCallbackPayload verifies that payload matches the exact fixed format
// produced by FormatCallbackPayload with canonical identifiers and no injected
// prose, paths, or secrets.
func IsFixedCallbackPayload(payload string) bool {
	lines := strings.Split(payload, "\n")
	if len(lines) != 6 || lines[0] != callbackPayloadHeader {
		return false
	}
	cbID, ok := strings.CutPrefix(lines[1], "callback_id=")
	if !ok || !isCanonicalUUID(cbID) {
		return false
	}
	reqID, ok := strings.CutPrefix(lines[2], "request_id=")
	if !ok || !isCanonicalUUID(reqID) {
		return false
	}
	evID, ok := strings.CutPrefix(lines[3], "event_id=")
	if !ok || (evID != "none" && !isCanonicalUUID(evID)) {
		return false
	}
	kind, ok := strings.CutPrefix(lines[4], "kind=")
	if !ok || !domain.ValidCallbackKind(kind) {
		return false
	}
	expected, err := FormatCallbackPayload(domain.RequestCallback{
		ID:        cbID,
		RequestID: reqID,
		EventID:   evIDOrEmpty(evID),
		Kind:      kind,
	})
	return err == nil && payload == expected
}

func evIDOrEmpty(raw string) string {
	if raw == "none" {
		return ""
	}
	return raw
}
