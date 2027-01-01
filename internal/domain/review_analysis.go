package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

var (
	reCauseHexSHA        = regexp.MustCompile(`(?i)\b(?:(?:commit|sha|rev|revision)\s+)?[0-9a-f]{7,64}\b`)
	reCauseLineRef       = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:at\s+)?(?:lines?|l)\s*\d+(?:\s*[-–:]\s*\d+)?(?:$|[^\p{L}\p{N}_])|:\d+(?:\s*[-–:]\s*\d+)?(?:$|[^\p{L}\p{N}_])`)
	reCauseRoundRef      = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:(?:round|раунд|attempt|попытка)\s*#?\d+|r0*\d+)(?:$|[^\p{L}\p{N}_])`)
	reCauseSpaceNorm     = regexp.MustCompile(`\s+`)
	reEvidenceNegated    = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:(?:not|never|un|non[-\s]?|cannot|can't|could\s+not|couldn't|unable\s+to|was\s+not|were\s+not|has\s+not|have\s+not|without|no)\s*(?:(?:been|be)\s+)?(?:reproduc\p{L}*|repro(?:$|[^\p{L}\p{N}_]))|(?:не\s+(?:было|был\p{L}*|удалось)\s+|не\s+|без\s+)воспроизв\p{L}*)`)
	reEvidenceStatic     = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:static\s+analysis|static\s+inspection|code\s+inspection|статическ\p{L}*\s+(?:анализ\p{L}*|проверк\p{L}*|инспекц\p{L}*))(?:$|[^\p{L}\p{N}_])`)
	reEvidenceReproduced = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:(?:reproduced|observed\s+output|test\s+failed|non-?zero\s+exit\s+code|exit\s+code\s*(?:=|:)?\s*[1-9]\d*|exited\s+with\s+(?:status|code)\s+[1-9]\d*|воспроизвед\p{L}*)(?:$|[^\p{L}\p{N}_])|(?:repro|fail|panic):)`)
)

var genericAmbiguousTitleWords = map[string]bool{
	"bug": true, "bugs": true, "fix": true, "issue": true, "issues": true,
	"error": true, "errors": true, "problem": true, "defect": true, "warning": true,
	"finding": true, "review": true, "code": true, "test": true, "check": true,
	"ошибка": true, "проблема": true, "дефект": true, "баг": true, "замечание": true,
}

// NormalizeFindingPath normalizes a finding's relative file path while
// preserving case (important on case-sensitive filesystems) and rejecting empty
// or traversal paths.
func NormalizeFindingPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	for strings.HasPrefix(s, "./") {
		s = strings.TrimPrefix(s, "./")
	}
	s = strings.TrimLeft(s, "/")
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "\x00") {
		return ""
	}
	return cleaned
}

// NormalizeFindingTitleForCauseKey removes volatile review metadata (commit
// SHAs, line/range references, round/attempt numbers, punctuation noise) while
// preserving meaningful identifiers and non-trivial defect wording.
func NormalizeFindingTitleForCauseKey(raw string) (string, int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0
	}
	s = reCauseHexSHA.ReplaceAllString(s, " ")
	s = reCauseLineRef.ReplaceAllString(s, " ")
	s = reCauseRoundRef.ReplaceAllString(s, " ")
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_':
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteByte(' ')
		}
	}
	norm := strings.TrimSpace(reCauseSpaceNorm.ReplaceAllString(b.String(), " "))
	if norm == "" {
		return "", 0
	}
	words := strings.Fields(norm)
	meaningful := 0
	for _, w := range words {
		if len([]rune(w)) < 2 || genericAmbiguousTitleWords[w] {
			continue
		}
		allDigits := true
		for _, r := range w {
			if !unicode.IsDigit(r) {
				allDigits = false
				break
			}
		}
		if allDigits {
			continue
		}
		meaningful++
	}
	return norm, meaningful
}

// ComputeFindingCauseKeyV1 computes Artel's versioned heuristic cause key for a
// revmux finding from its normalized case-preserving relative path and
// normalized title. Line numbers, commit SHAs, round numbers, source order, and
// lenses are excluded so edits or roster changes keep matching the same defect.
// Blank or ambiguous inputs return ("", "") and MUST never trigger auto-stop.
func ComputeFindingCauseKeyV1(file, title string) (string, string) {
	normPath := NormalizeFindingPath(file)
	if normPath == "" {
		return "", ""
	}
	normTitle, meaningful := NormalizeFindingTitleForCauseKey(title)
	if normTitle == "" || meaningful < 2 {
		return "", ""
	}
	sum := sha256.Sum256([]byte(FindingFingerprintVersionV1 + "\x00" + normPath + "\x00" + normTitle))
	return FindingFingerprintVersionV1 + ":" + hex.EncodeToString(sum[:8]), FindingFingerprintVersionV1
}

// ClassifyFindingSurface classifies whether a finding's file path belongs to
// product code or a test harness/fixture. A test_harness classification NEVER
// automatically downgrades a blocking severity finding.
func ClassifyFindingSurface(file string) string {
	norm := NormalizeFindingPath(file)
	if norm == "" {
		return FindingSurfaceUnknown
	}
	lower := strings.ToLower(norm)
	base := path.Base(lower)
	switch {
	case strings.HasSuffix(base, "_test.go"),
		strings.HasSuffix(base, "_test.py"),
		strings.HasSuffix(base, "_test.ts"),
		strings.HasSuffix(base, "_test.js"),
		strings.HasSuffix(base, ".test.ts"),
		strings.HasSuffix(base, ".test.js"),
		strings.HasSuffix(base, ".spec.ts"),
		strings.HasSuffix(base, ".spec.js"),
		strings.HasPrefix(base, "test_"),
		strings.Contains(base, "testutil"),
		strings.Contains(base, "test_helper"),
		strings.Contains(base, "fake_"),
		strings.Contains(base, "stub_"),
		strings.Contains(base, "mock_"):
		return FindingSurfaceTestHarness
	}
	for seg := range strings.SplitSeq(lower, "/") {
		switch seg {
		case "test", "tests", "testdata", "fixture", "fixtures", "mock", "mocks", "__tests__":
			return FindingSurfaceTestHarness
		}
	}
	return FindingSurfaceProduct
}

// ClassifyFindingCategory maps a native revmux finding into Artel's three-way
// policy taxonomy without ever downgrading critical/major findings or
// fabricating certainty when minor text is ambiguous.
func ClassifyFindingCategory(f RequestReviewFinding) string {
	switch f.Severity {
	case "critical", "major":
		return FindingClassBlockingBreakage
	case "minor":
		combined := strings.ToLower(f.Title + " " + f.Body + " " + f.Reason)
		for _, kw := range []string{"deferred", "tech debt", "technical debt", "follow-up", "followup", "hardening", "refactor", "отложен", "долг"} {
			if strings.Contains(combined, kw) {
				return FindingClassDeferredDebt
			}
		}
		for _, kw := range []string{"recommend", "suggestion", "cosmetic", "style", "naming", "wording", "phrasing", "comment", "рекоменд", "космети"} {
			if strings.Contains(combined, kw) {
				return FindingClassRecommendation
			}
		}
		return FindingClassUnknown
	default:
		return FindingClassUnknown
	}
}

// ClassifyFindingEvidenceMode inspects native revmux finding text for explicit
// reproduction vs static-analysis markers, handling negations and ambiguous
// combinations conservatively and strictly returning "unknown" when the
// external revmux payload does not unambiguously prove either mode.
func ClassifyFindingEvidenceMode(f RequestReviewFinding) string {
	combined := strings.TrimSpace(f.Verdict + " " + f.Reason + " " + f.Body)
	if combined == "" {
		return FindingEvidenceUnknown
	}
	negated := reEvidenceNegated.MatchString(combined)
	isStatic := reEvidenceStatic.MatchString(combined)
	if negated {
		if isStatic {
			return FindingEvidenceStatic
		}
		return FindingEvidenceUnknown
	}
	isRepro := reEvidenceReproduced.MatchString(combined)
	if isRepro && isStatic {
		return FindingEvidenceUnknown
	}
	if isRepro {
		return FindingEvidenceReproduced
	}
	if isStatic {
		return FindingEvidenceStatic
	}
	return FindingEvidenceUnknown
}

// BuildReviewContractBoundary returns the explicit metadata documenting which
// review fields come natively from external revmux JSON vs Artel heuristics.
func BuildReviewContractBoundary(findingsTruncated bool) *ReviewContractBoundary {
	return &ReviewContractBoundary{
		ExternalRevmuxSchema: "revmux_json_v1",
		NativeFields: []string{
			"severity", "file", "line", "end_line", "title", "body", "fix",
			"verdict", "reason", "sources", "lenses", "gate_passed", "gating_count",
		},
		HeuristicFields: []string{
			"classification", "surface", "evidence_mode", "cause_key", "lineage",
		},
		GateAuthoritative: true,
		FindingsTruncated: findingsTruncated,
	}
}

// CardReviewRepeatMatch describes overlapping blocking heuristic cause keys
// between two consecutive verified failed review rounds on distinct result
// versions.
type CardReviewRepeatMatch struct {
	PriorReviewID      string
	PriorResultVersion int64
	FingerprintVersion string
	CauseKeys          []string
	CauseSummary       string
	MatchedFindings    []CardReviewRepeatFindingMatch
}

func isGatingSeverity(sev string) bool {
	return sev == "critical" || sev == "major"
}

func findPreviousVerifiedFailedRound(priorReviews []CardReview, currentResultVersion int64) (*CardReview, bool) {
	for i := len(priorReviews) - 1; i >= 0; i-- {
		pr := priorReviews[i]
		switch pr.State {
		case RequestReviewPassed:
			// A verified PASS breaks any consecutive failed-return streak.
			return nil, false
		case RequestReviewFailed:
			if pr.ResultVersion == currentResultVersion {
				// Same-version retry is not a distinct rework return; keep looking back.
				continue
			}
			if pr.ResultVersion < currentResultVersion {
				cp := pr
				return &cp, true
			}
		default:
			// Technical errors, degraded rosters, and interrupted rounds do not
			// count as verified returns and do not reset or increment the streak.
			continue
		}
	}
	return nil, false
}

func indexGatingFindingsByCauseKey(rv *CardReview) map[string]RequestReviewFinding {
	out := make(map[string]RequestReviewFinding)
	if rv == nil {
		return out
	}
	for _, f := range rv.Findings {
		if !isGatingSeverity(f.Severity) {
			continue
		}
		key := f.CauseKey
		if key == "" {
			key, _ = ComputeFindingCauseKeyV1(f.File, f.Title)
		}
		if key == "" {
			continue
		}
		if _, exists := out[key]; !exists {
			out[key] = f
		}
	}
	return out
}

// AnnotateCardReview populates deterministic Artel-side finding annotations,
// prior-round lineage, and explicit ContractBoundary metadata on rv without
// ever altering revmux's authoritative gate_passed / gating_count verdict.
// When rv is a verified failed round whose blocking cause_keys overlap with the
// immediately preceding verified failed round on a prior result version, it
// returns a non-nil CardReviewRepeatMatch.
func AnnotateCardReview(rv *CardReview, priorReviews []CardReview) *CardReviewRepeatMatch {
	if rv == nil {
		return nil
	}
	if rv.State == RequestReviewPassed || rv.State == RequestReviewFailed || rv.State == RequestReviewDegraded {
		rv.ContractBoundary = BuildReviewContractBoundary(rv.FindingsTruncated)
	}
	prevFailed, hasPrev := findPreviousVerifiedFailedRound(priorReviews, rv.ResultVersion)
	prevByKey := indexGatingFindingsByCauseKey(prevFailed)

	var (
		seenKeys []string
		seenSet  = make(map[string]bool)
		matches  []CardReviewRepeatFindingMatch
	)
	for i := range rv.Findings {
		f := &rv.Findings[i]
		f.Classification = ClassifyFindingCategory(*f)
		f.Surface = ClassifyFindingSurface(f.File)
		f.EvidenceMode = ClassifyFindingEvidenceMode(*f)
		key, ver := ComputeFindingCauseKeyV1(f.File, f.Title)
		f.CauseKey = key
		f.FingerprintVersion = ver
		if hasPrev && key != "" && isGatingSeverity(f.Severity) {
			if prevMatch, ok := prevByKey[key]; ok {
				f.Lineage = FindingLineageRepeated
				f.PriorReviewID = prevFailed.ID
				f.PriorFindingID = prevMatch.ID
				if !seenSet[key] {
					seenSet[key] = true
					seenKeys = append(seenKeys, key)
					matches = append(matches, CardReviewRepeatFindingMatch{
						FindingID:      f.ID,
						PriorFindingID: prevMatch.ID,
						File:           NormalizeFindingPath(f.File),
						Title:          strings.TrimSpace(f.Title),
						CauseKey:       key,
					})
				}
				continue
			}
		}
		f.Lineage = FindingLineageNew
	}
	if rv.State != RequestReviewFailed || !hasPrev || len(matches) == 0 {
		return nil
	}
	slices.Sort(seenKeys)
	summary := formatRepeatCauseSummary(matches)
	return &CardReviewRepeatMatch{
		PriorReviewID:      prevFailed.ID,
		PriorResultVersion: prevFailed.ResultVersion,
		FingerprintVersion: FindingFingerprintVersionV1,
		CauseKeys:          seenKeys,
		CauseSummary:       summary,
		MatchedFindings:    matches,
	}
}

func formatRepeatCauseSummary(matches []CardReviewRepeatFindingMatch) string {
	if len(matches) == 0 {
		return ""
	}
	first := matches[0]
	label := first.Title
	if first.File != "" && label != "" {
		label = first.File + ": " + label
	} else if label == "" {
		label = first.File
	}
	if len(matches) == 1 {
		return fmt.Sprintf("heuristic repeat (%s): %s", first.CauseKey, label)
	}
	return fmt.Sprintf("heuristic repeat (%d matching causes, e.g. %s: %s)", len(matches), first.CauseKey, label)
}
