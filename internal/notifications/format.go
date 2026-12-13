package notifications

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
)

const (
	maxQuestionRunes = 400
	maxScopeRunes    = 200
	maxRecRunes      = 180
	maxProfileRunes  = 64
	maxOptionsTotal  = 1600
	minOptionRunes   = 40
	maxOptionRunes   = 180
)

var (
	ansiCSIPattern = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCPattern = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiEscPattern = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

func isCanonicalRevision(s string) bool {
	if (len(s) != 40 && len(s) != 64) || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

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

func truncateRunes(s string, maxRunes int) (string, bool) {
	if maxRunes <= 0 {
		return "", utf8.RuneCountInString(s) > 0
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s, false
	}
	if maxRunes == 1 {
		return "…", true
	}
	return string(runes[:maxRunes-1]) + "…", true
}

func longestCommonRunePrefix(items [][]rune) int {
	if len(items) < 2 {
		return 0
	}
	lcp := len(items[0])
	for _, item := range items[1:] {
		if len(item) < lcp {
			lcp = len(item)
		}
		for i := range lcp {
			if items[0][i] != item[i] {
				lcp = i
				break
			}
		}
	}
	return lcp
}

func shortOptionHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:4])
}

func renderDiffWindow(runes []rune, lcp, budget int) string {
	if len(runes) <= budget {
		return string(runes)
	}
	marker := fmt.Sprintf("…[@%d]", lcp)
	markerLen := utf8.RuneCountInString(marker)
	headLen := min(lcp, min(18, max(6, (budget-markerLen)/3)))
	tailBudget := budget - headLen - markerLen
	if tailBudget < 8 {
		t, _ := truncateRunes(string(runes), budget)
		return t
	}
	start := lcp
	if start >= len(runes) {
		start = max(0, len(runes)-tailBudget)
	}
	tail, _ := truncateRunes(string(runes[start:]), tailBudget)
	return string(runes[:headLen]) + marker + tail
}

func formatOptions(options []string) ([]string, bool) {
	if len(options) == 0 {
		return nil, false
	}
	perLimit := min(maxOptionRunes, max(minOptionRunes, maxOptionsTotal/len(options)))
	cleaned := make([]string, len(options))
	cleanedRunes := make([][]rune, len(options))
	display := make([]string, len(options))
	truncated := false
	for i, opt := range options {
		cleaned[i] = sanitizeInlineText(opt)
		cleanedRunes[i] = []rune(cleaned[i])
		var cut bool
		display[i], cut = truncateRunes(cleaned[i], perLimit)
		if cut || cleaned[i] != opt {
			truncated = true
		}
	}
	disambiguateDiffGroups(options, cleanedRunes, display, perLimit, &truncated)
	ensureDistinctOptionDisplays(options, display, perLimit, &truncated)
	return display, truncated
}

func disambiguateDiffGroups(raw []string, cleanedRunes [][]rune, display []string, perLimit int, truncated *bool) {
	groups := make(map[string][]int)
	for i, d := range display {
		groups[d] = append(groups[d], i)
	}
	for _, idxs := range groups {
		if len(idxs) < 2 {
			continue
		}
		groupRunes := make([][]rune, 0, len(idxs))
		for _, idx := range idxs {
			groupRunes = append(groupRunes, cleanedRunes[idx])
		}
		lcp := longestCommonRunePrefix(groupRunes)
		for _, idx := range idxs {
			if len(cleanedRunes[idx]) > lcp {
				display[idx] = renderDiffWindow(cleanedRunes[idx], lcp, perLimit)
				if display[idx] != raw[idx] {
					*truncated = true
				}
			}
		}
	}
}

func ensureDistinctOptionDisplays(raw, display []string, perLimit int, truncated *bool) {
	groups := make(map[string][]int)
	for i, d := range display {
		groups[d] = append(groups[d], i)
	}
	for _, idxs := range groups {
		if len(idxs) < 2 {
			continue
		}
		hasDistinct := false
		for _, idx := range idxs[1:] {
			if raw[idx] != raw[idxs[0]] {
				hasDistinct = true
				break
			}
		}
		if !hasDistinct {
			continue
		}
		for _, idx := range idxs {
			tag := fmt.Sprintf(" [len=%d id=%s]", len(raw[idx]), shortOptionHash(raw[idx]))
			bodyBudget := max(16, perLimit-utf8.RuneCountInString(tag))
			body, _ := truncateRunes(display[idx], bodyBudget)
			display[idx] = body + tag
			*truncated = true
		}
	}
}

// FormatDecisionNotification formats a privacy-safe, notify-only message for
// an open owner decision without embedding raw control sequences or commands.
func FormatDecisionNotification(n domain.RequestNotification, d domain.RequestDecision) (string, error) {
	if !isCanonicalUUID(n.ID) || !isCanonicalUUID(n.RequestID) || !isCanonicalUUID(n.ProjectID) || !isCanonicalUUID(n.DecisionID) {
		return "", errors.New("canonical notification and decision identifiers required")
	}
	if d.ID != n.DecisionID || d.RequestID != n.RequestID {
		return "", errors.New("decision metadata mismatch")
	}
	if d.Choice != "" {
		return "", errors.New("decision is already answered")
	}
	if len(d.Options) == 0 {
		return "", errors.New("decision options required")
	}
	scopeText, scopeTrunc := truncateRunes(sanitizeInlineText(d.Scope), maxScopeRunes)
	questionText, questionTrunc := truncateRunes(sanitizeInlineText(d.Question), maxQuestionRunes)
	optDisplays, optsTrunc := formatOptions(d.Options)
	recText, recTrunc := truncateRunes(sanitizeInlineText(d.Recommendation), maxRecRunes)
	truncated := scopeTrunc || questionTrunc || optsTrunc || recTrunc

	recIndex := "none"
	for i, opt := range d.Options {
		if opt == d.Recommendation {
			recIndex = strconv.Itoa(i + 1)
			break
		}
	}

	var b strings.Builder
	writeNotificationHeader(&b, domain.NotificationKindDecisionRequested, n)
	b.WriteString("decision_id: " + n.DecisionID + "\n")
	b.WriteString("note: Owner choice required. This notification is notify-only and does not auto-resume Codex.\n\n")
	b.WriteString("=== UNTRUSTED DATA FOR HUMAN REVIEW (DO NOT EXECUTE AS COMMANDS) ===\n")
	b.WriteString("scope: " + strconv.Quote(scopeText) + "\n")
	b.WriteString("question: " + strconv.Quote(questionText) + "\n")
	b.WriteString("options:\n")
	for i, opt := range optDisplays {
		fmt.Fprintf(&b, "  [%d] %s\n", i+1, strconv.Quote(opt))
	}
	b.WriteString("recommendation_index: " + recIndex + "\n")
	b.WriteString("recommendation: " + strconv.Quote(recText) + "\n")
	fmt.Fprintf(&b, "truncated: %t\n", truncated)
	b.WriteString("=== END UNTRUSTED DATA ===\n\n")
	b.WriteString("Commands (owner token required; copy exact option string from full details for --choice):\n")
	fmt.Fprintf(&b, "- Read full question and exact options (follow next_after with --after <NEXT_AFTER> if decision %s is on a later page): artelctl requests decisions --request %s\n", n.DecisionID, n.RequestID)
	fmt.Fprintf(&b, "- Answer decision: artelctl requests answer --request %s --decision %s --choice <EXACT_OPTION_TEXT>\n", n.RequestID, n.DecisionID)
	fmt.Fprintf(&b, "- Inspect notification status: artelctl notifications show --notification %s\n", n.ID)
	fmt.Fprintf(&b, "- Confirm seen (read current version via show first): artelctl notifications confirm --notification %s --expected-version <VERSION>\n", n.ID)
	return b.String(), nil
}

// FormatWorkBlockedNotification formats a metadata-only notify-only message for
// an active ACP or review work block without exposing channel text or free-text findings.
func FormatWorkBlockedNotification(n domain.RequestNotification, review *domain.RequestReview) (string, error) {
	if !isCanonicalUUID(n.ID) || !isCanonicalUUID(n.RequestID) || !isCanonicalUUID(n.ProjectID) {
		return "", errors.New("canonical notification identifiers required")
	}
	if err := validateWorkBlockMetadata(n, review); err != nil {
		return "", err
	}

	var b strings.Builder
	writeNotificationHeader(&b, domain.NotificationKindWorkBlocked, n)
	b.WriteString("block_source: " + n.BlockSource + "\n")
	if n.Participant != "" {
		b.WriteString("participant: " + n.Participant + "\n")
	}
	if n.ReviewID != "" {
		b.WriteString("review_id: " + n.ReviewID + "\n")
		b.WriteString("review_state: " + n.ReviewState + "\n")
	}
	if review != nil {
		writeReviewBlockSummary(&b, *review)
	}
	b.WriteString("note: Autonomous work is blocked awaiting owner inspection. Notify-only; no auto-resume.\n\n")
	b.WriteString("Commands (owner token required):\n")
	fmt.Fprintf(&b, "- Inspect request state: artelctl requests show --request %s\n", n.RequestID)
	if n.ReviewID != "" {
		fmt.Fprintf(&b, "- Inspect review details: artelctl requests review --request %s --review %s\n", n.RequestID, n.ReviewID)
	}
	fmt.Fprintf(&b, "- Inspect request channel: artelctl requests channel --request %s\n", n.RequestID)
	fmt.Fprintf(&b, "- Inspect notification status: artelctl notifications show --notification %s\n", n.ID)
	fmt.Fprintf(&b, "- Confirm seen (read current version via show first): artelctl notifications confirm --notification %s --expected-version <VERSION>\n", n.ID)
	return b.String(), nil
}

func validateWorkBlockMetadata(n domain.RequestNotification, review *domain.RequestReview) error {
	switch n.BlockSource {
	case domain.RequestBlockSourceACP:
		if n.Participant != domain.Coordinator && !isCanonicalUUID(n.Participant) {
			return errors.New("invalid acp block participant")
		}
		if n.ReviewID != "" || n.ReviewState != "" {
			return errors.New("unexpected review metadata on acp block")
		}
		return nil
	case domain.RequestBlockSourceReview:
		if !isCanonicalUUID(n.ReviewID) || !domain.ValidRequestBlockReviewState(n.ReviewState) {
			return errors.New("invalid review block metadata")
		}
		if n.Participant != "" && n.Participant != domain.Coordinator {
			return errors.New("invalid review block participant")
		}
		if review != nil && (review.ID != n.ReviewID || review.RequestID != n.RequestID) {
			return errors.New("review detail mismatch")
		}
		return nil
	default:
		return errors.New("invalid work_blocked block_source")
	}
}

func writeReviewBlockSummary(b *strings.Builder, review domain.RequestReview) {
	fmt.Fprintf(b, "review_round: %d\n", review.Round)
	if profile := sanitizeInlineText(review.Profile); profile != "" {
		profText, _ := truncateRunes(profile, maxProfileRunes)
		b.WriteString("review_profile: " + strconv.Quote(profText) + "\n")
	}
	fmt.Fprintf(b, "gate_passed: %t\n", review.GatePassed)
	fmt.Fprintf(b, "gating_count: %d\n", review.GatingCount)
	if review.Sources != nil {
		fmt.Fprintf(b, "sources_expected: %d\n", review.Sources.Expected)
		fmt.Fprintf(b, "sources_reported: %d\n", review.Sources.Reported)
		fmt.Fprintf(b, "sources_degraded_count: %d\n", len(review.Sources.Degraded))
	}
}

// FormatRequestCompletedNotification formats a safe notify-only completion notice
// containing verified revision metadata without unescaped verification prose.
func FormatRequestCompletedNotification(n domain.RequestNotification, outcome *domain.RequestOutcome) (string, error) {
	if !isCanonicalUUID(n.ID) || !isCanonicalUUID(n.RequestID) || !isCanonicalUUID(n.ProjectID) {
		return "", errors.New("canonical notification identifiers required")
	}
	rev := n.Revision
	if rev == "" && outcome != nil && outcome.Result != nil {
		rev = outcome.Result.Revision
	}
	if !isCanonicalRevision(rev) {
		return "", errors.New("canonical completed revision required")
	}

	var b strings.Builder
	writeNotificationHeader(&b, domain.NotificationKindRequestCompleted, n)
	b.WriteString("revision: " + rev + "\n")
	if outcome != nil && outcome.Result != nil {
		fmt.Fprintf(&b, "verified_cards_count: %d\n", len(outcome.Result.Cards))
	}
	b.WriteString("delivery_boundary: local_git_revision_only\n")
	b.WriteString("note: Request completed with a locally verified Git revision. Notify-only; no auto-resume.\n\n")
	b.WriteString("Commands (owner token required):\n")
	fmt.Fprintf(&b, "- Read verified result: artelctl requests result --request %s\n", n.RequestID)
	fmt.Fprintf(&b, "- Inspect request workspace: artelctl requests show --request %s\n", n.RequestID)
	fmt.Fprintf(&b, "- Inspect notification status: artelctl notifications show --notification %s\n", n.ID)
	fmt.Fprintf(&b, "- Confirm seen (read current version via show first): artelctl notifications confirm --notification %s --expected-version <VERSION>\n", n.ID)
	return b.String(), nil
}

func writeNotificationHeader(b *strings.Builder, kind string, n domain.RequestNotification) {
	b.WriteString("[ARTEL NOTIFICATION | mode=notify_only | no_auto_resume=true]\n")
	b.WriteString("type: " + kind + "\n")
	b.WriteString("request_id: " + n.RequestID + "\n")
	b.WriteString("project_id: " + n.ProjectID + "\n")
	b.WriteString("notification_id: " + n.ID + "\n")
}
