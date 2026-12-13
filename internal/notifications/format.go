package notifications

import (
	"errors"
	"regexp"
	"strings"
	"unicode"

	"github.com/lllypuk/artel/internal/domain"
)

var (
	ansiCSIPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCPattern = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiEscPattern = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

func isStrippedRune(r rune) bool {
	if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
		return true
	}
	switch {
	case r == 0x061c, r == 0xfeff:
		return true
	case r >= 0x200b && r <= 0x200f:
		return true
	case r >= 0x202a && r <= 0x202e:
		return true
	case r >= 0x2066 && r <= 0x2069:
		return true
	default:
		return unicode.Is(unicode.Cf, r) && r != 0x200d
	}
}

func sanitizeInlineText(raw string) string {
	s := ansiOSCPattern.ReplaceAllString(raw, " ")
	s = ansiCSIPattern.ReplaceAllString(s, " ")
	s = ansiEscPattern.ReplaceAllString(s, " ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case isStrippedRune(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// FormatNotificationSignal builds a fixed, opaque passive notification signal
// carrying only the event kind and canonical notification UUID so zero sensitive
// text, questions, options, reasons, or file paths appear in argv, OS banners,
// or child environments.
func FormatNotificationSignal(n domain.RequestNotification) (string, error) {
	if !isCanonicalUUID(n.ID) {
		return "", errors.New("canonical notification UUID required")
	}
	if !domain.ValidNotificationKind(n.Kind) {
		return "", errors.New("valid notification kind required")
	}
	return "artel:" + n.Kind + ":" + n.ID, nil
}

// IsOpaqueNotificationSignal reports whether signal matches artel:<kind>:<uuid>
// with no untrusted content, control characters, or leading option dashes.
func IsOpaqueNotificationSignal(signal string) bool {
	prefix, rest, ok := strings.Cut(signal, ":")
	if !ok || prefix != "artel" {
		return false
	}
	kind, id, ok := strings.Cut(rest, ":")
	if !ok || !domain.ValidNotificationKind(kind) {
		return false
	}
	return isCanonicalUUID(id)
}
