// Package tui implements the read-only Russian terminal overview for Artel.
package tui

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const minTruncatedSecretPrefixRunes = 4

// RedactSecret replaces every occurrence of a known non-empty credential — as
// well as any credential prefix truncated at a preview ellipsis ('…') — before
// sanitization, line wrapping, or terminal truncation so neither full tokens
// nor boundary-sliced prefixes from overview previews can ever reach the TTY.
func RedactSecret(raw, secret string) string {
	if secret == "" || raw == "" {
		return raw
	}
	out := strings.ReplaceAll(raw, secret, "[СКРЫТО]")
	if !strings.ContainsRune(out, '…') {
		return out
	}
	return redactTruncatedSecretPrefixes(out, secret)
}

func redactTruncatedSecretPrefixes(s, secret string) string {
	secretRunes := []rune(secret)
	if len(secretRunes) < 2 {
		return s
	}
	minPrefix := min(minTruncatedSecretPrefixRunes, len(secretRunes))
	prefixByteLens := make([]int, 0, len(secretRunes)-minPrefix)
	bytePos := 0
	for i, r := range secretRunes {
		bytePos += utf8.RuneLen(r)
		runeCount := i + 1
		if runeCount >= minPrefix && runeCount < len(secretRunes) {
			prefixByteLens = append(prefixByteLens, bytePos)
		}
	}
	if len(prefixByteLens) == 0 {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for idx := 0; idx < len(s); {
		pos := strings.IndexRune(s[idx:], '…')
		if pos < 0 {
			b.WriteString(s[last:])
			break
		}
		ellIdx := idx + pos
		seg := s[last:ellIdx]
		matched := 0
		for j := len(prefixByteLens) - 1; j >= 0; j-- {
			plen := prefixByteLens[j]
			if plen <= len(seg) && strings.HasSuffix(seg, secret[:plen]) {
				matched = plen
				break
			}
		}
		if matched > 0 {
			b.WriteString(seg[:len(seg)-matched])
			b.WriteString("[СКРЫТО]…")
		} else {
			b.WriteString(seg)
			b.WriteRune('…')
		}
		last = ellIdx + utf8.RuneLen('…')
		idx = last
	}
	return b.String()
}

// FormatExactRepr produces a single-line, strictly injective quoted representation
// (after secret redaction) suitable for displaying exact CLI option values,
// recommendations, and recorded choices without ambiguity or raw terminal escapes.
// Outer double quotes delimit the value; literal quotes, backslashes, control/BiDi
// runes, non-ASCII spaces, and leading/trailing/repeated ASCII spaces are Go-escaped
// so distinct values never collide and strconv.Unquote recovers the exact value.
func FormatExactRepr(raw, secret string) string {
	redacted := RedactSecret(raw, secret)
	runes := []rune(redacted)
	var b strings.Builder
	b.Grow(len(redacted) + 2)
	b.WriteByte('"')
	for i, r := range runes {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == ' ':
			prevSpace := i > 0 && runes[i-1] == ' '
			nextSpace := i+1 < len(runes) && runes[i+1] == ' '
			if i == 0 || i == len(runes)-1 || prevSpace || nextSpace {
				b.WriteString(`\x20`)
			} else {
				b.WriteByte(' ')
			}
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case unicode.IsSpace(r), r < 0x20, isStrippedRune(r), !unicode.IsGraphic(r):
			quoted := strconv.QuoteRuneToASCII(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// FormatBashArg returns a Bash-safe literal token ('...' or ANSI-C $'...') that
// passes the exact UTF-8 bytes of the redacted value to a CLI flag in bash without
// variable expansion, command substitution, globbing, or trailing-newline stripping.
func FormatBashArg(raw, secret string) string {
	redacted := RedactSecret(raw, secret)
	if !needsBashANSIC(redacted) {
		return "'" + redacted + "'"
	}
	runes := []rune(redacted)
	var b strings.Builder
	b.Grow(len(redacted) + 4)
	b.WriteString("$'")
	for i, r := range runes {
		switch {
		case r == '\'':
			b.WriteString(`\'`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == ' ':
			prevSpace := i > 0 && runes[i-1] == ' '
			nextSpace := i+1 < len(runes) && runes[i+1] == ' '
			if i == 0 || i == len(runes)-1 || prevSpace || nextSpace {
				b.WriteString(`\x20`)
			} else {
				b.WriteByte(' ')
			}
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsSpace(r), r < 0x20, isStrippedRune(r), !unicode.IsGraphic(r):
			var buf [utf8.UTFMax]byte
			n := utf8.EncodeRune(buf[:], r)
			for j := range n {
				fmt.Fprintf(&b, `\x%02x`, buf[j])
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func needsBashANSIC(s string) bool {
	if s == "" {
		return false
	}
	runes := []rune(s)
	for i, r := range runes {
		switch {
		case r == '\'':
			return true
		case r == ' ':
			prevSpace := i > 0 && runes[i-1] == ' '
			nextSpace := i+1 < len(runes) && runes[i+1] == ' '
			if i == 0 || i == len(runes)-1 || prevSpace || nextSpace {
				return true
			}
		case r == '\n', r == '\r', r == '\t':
			return true
		case unicode.IsSpace(r), r < 0x20, isStrippedRune(r), !unicode.IsGraphic(r):
			return true
		}
	}
	return false
}

var (
	ansiOSCPattern = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?`)
	ansiDCSPattern = regexp.MustCompile(`\x1b[PX^_][^\x1b]*(?:\x1b\\)?`)
	ansiCSIPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiEscPattern = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

func isStrippedRune(r rune) bool {
	if r == 0x1b || r < 0x20 || (r >= 0x7f && r <= 0x9f) {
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
		return unicode.Is(unicode.Cf, r)
	}
}

func stripEscapeSequences(raw string) string {
	if !strings.ContainsRune(raw, 0x1b) {
		return raw
	}
	s := ansiOSCPattern.ReplaceAllString(raw, "")
	s = ansiDCSPattern.ReplaceAllString(s, "")
	s = ansiCSIPattern.ReplaceAllString(s, "")
	s = ansiEscPattern.ReplaceAllString(s, "")
	return strings.ReplaceAll(s, "\x1b", "")
}

// SanitizePreservingSpaces strips escape sequences, control characters, and
// BiDi overrides while keeping intentional layout spaces intact.
func SanitizePreservingSpaces(raw string) string {
	s := stripEscapeSequences(strings.ToValidUTF8(raw, " "))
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
	return b.String()
}

// SanitizeInline neutralizes ANSI/OSC/DCS escape sequences, control characters,
// BiDi overrides, and line breaks for safe single-line terminal rendering.
func SanitizeInline(raw string) string {
	return strings.Join(strings.Fields(SanitizePreservingSpaces(raw)), " ")
}

// SanitizeMultiline neutralizes ANSI/control/BiDi sequences while preserving
// clean newline-delimited paragraphs for detail views.
func SanitizeMultiline(raw string) string {
	s := stripEscapeSequences(strings.ToValidUTF8(raw, " "))
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteByte('\n')
		case r == '\t':
			b.WriteString("  ")
		case isStrippedRune(r):
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimRight(b.String(), " \n")
}

// RuneWidth returns the approximate monospace terminal column width of r.
func RuneWidth(r rune) int {
	if isStrippedRune(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

var wideRuneRanges = [][2]rune{
	{0x1100, 0x115f},
	{0x2329, 0x232a},
	{0x2e80, 0x303e},
	{0x3040, 0xa4cf},
	{0xac00, 0xd7a3},
	{0xf900, 0xfaff},
	{0xfe10, 0xfe19},
	{0xfe30, 0xfe6f},
	{0xff00, 0xff60},
	{0xffe0, 0xffe6},
	{0x1f300, 0x1faff},
	{0x20000, 0x3fffd},
}

func isWideRune(r rune) bool {
	for _, span := range wideRuneRanges {
		if r >= span[0] && r <= span[1] {
			return true
		}
	}
	return false
}

// DisplayWidth returns the monospace column width of a sanitized string.
func DisplayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += RuneWidth(r)
	}
	return w
}

// Truncate fits s into at most maxWidth terminal columns, appending an ellipsis
// when truncation occurs.
func Truncate(s string, maxWidth int) string {
	if maxWidth <= 0 {
		return ""
	}
	if DisplayWidth(s) <= maxWidth {
		return s
	}
	if maxWidth == 1 {
		return "…"
	}
	limit := maxWidth - 1
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if w+rw > limit {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	b.WriteRune('…')
	return b.String()
}

// PadRight truncates or space-pads s to exactly width terminal columns.
func PadRight(s string, width int) string {
	if width <= 0 {
		return ""
	}
	t := Truncate(s, width)
	rem := width - DisplayWidth(t)
	if rem <= 0 {
		return t
	}
	return t + strings.Repeat(" ", rem)
}

// WrapPreservingSpaces wraps sanitized text into lines of at most width columns
// without collapsing repeated spaces (used for exact option/recommendation strings).
func WrapPreservingSpaces(text string, width int) []string {
	if width <= 0 {
		return nil
	}
	clean := SanitizePreservingSpaces(text)
	if clean == "" {
		return []string{""}
	}
	return splitHardWord(clean, width)
}

// WrapText wraps sanitized multi-line text so every output line fits within width columns.
func WrapText(text string, width int) []string {
	if width <= 0 {
		return nil
	}
	clean := SanitizeMultiline(text)
	if clean == "" {
		return []string{""}
	}
	paragraphs := strings.Split(clean, "\n")
	lines := make([]string, 0, len(paragraphs))
	for _, para := range paragraphs {
		if strings.TrimSpace(para) == "" {
			lines = append(lines, "")
			continue
		}
		lines = append(lines, wrapParagraph(para, width)...)
	}
	return lines
}

func wrapParagraph(para string, width int) []string {
	words := strings.Fields(para)
	if len(words) == 0 {
		return []string{""}
	}
	var out []string
	var cur strings.Builder
	curW := 0
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
			curW = 0
		}
	}
	for _, word := range words {
		ww := DisplayWidth(word)
		if ww > width {
			flush()
			out = append(out, splitHardWord(word, width)...)
			continue
		}
		if curW == 0 {
			cur.WriteString(word)
			curW = ww
			continue
		}
		if curW+1+ww <= width {
			cur.WriteByte(' ')
			cur.WriteString(word)
			curW += 1 + ww
			continue
		}
		flush()
		cur.WriteString(word)
		curW = ww
	}
	flush()
	return out
}

func splitHardWord(word string, width int) []string {
	var out []string
	var cur strings.Builder
	curW := 0
	for _, r := range word {
		rw := RuneWidth(r)
		if rw > width {
			rw = 1
		}
		if curW > 0 && curW+rw > width {
			out = append(out, cur.String())
			cur.Reset()
			curW = 0
		}
		cur.WriteRune(r)
		curW += rw
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}
