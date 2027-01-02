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
	"unicode/utf8"
)

var (
	reCauseHexSHA        = regexp.MustCompile(`(?i)\b(?:(?:commit|sha|rev|revision)\s+)?[0-9a-f]{7,64}\b`)
	reCauseLineRef       = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:at\s+)?(?:lines?|l)\s*\d+(?:\s*[-–:]\s*\d+)?(?:$|[^\p{L}\p{N}_])|:\d+(?:\s*[-–:]\s*\d+)?(?:$|[^\p{L}\p{N}_])`)
	reCauseRoundRef      = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:(?:round|раунд|attempt|попытка)\s*#?\d+|r0*\d+)(?:$|[^\p{L}\p{N}_])`)
	reCauseSpaceNorm     = regexp.MustCompile(`\s+`)
	reEvidenceNegated    = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:(?:not|never|un|non[-\s]?|cannot|can't|could\s+not|couldn't|unable\s+to|was\s+not|were\s+not|has\s+not|have\s+not|without|no)\s*(?:(?:been|be)\s+)?(?:reproduc\p{L}*|repro(?:$|[^\p{L}\p{N}_]))|(?:не\s+(?:было|был\p{L}*|удалось)\s+|не\s+|без\s+)воспроизв\p{L}*)`)
	reEvidenceStatic     = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:static\s+analysis|static\s+inspection|code\s+inspection|статическ\p{L}*\s+(?:анализ\p{L}*|проверк\p{L}*|инспекц\p{L}*))(?:$|[^\p{L}\p{N}_])`)
	reEvidenceReproduced = regexp.MustCompile(`(?i)(?:^|[^\p{L}\p{N}_])(?:(?:reproduced|observed\s+output|test\s+failed|non-?zero\s+exit\s+code|exit\s+code\s*(?:=|:)?\s*[1-9]\d*|exited\s+with\s+(?:status|code)\s+[1-9]\d*|воспроизвед\p{L}*)(?:$|[^\p{L}\p{N}_])|(?:repro|fail|panic):)`)
	reStructuredID       = regexp.MustCompile(`^[\p{L}][\p{L}\p{N}._:/-]{1,127}$`)
	reStructuredLine     = regexp.MustCompile(`(?i)^\s*(?:[-*]\s+)?(?:\*\*)?(criterion|criteria|критерий|mechanism|rule|механизм|правило|effect|consequence|эффект|следствие|control|control[-\s]case|контроль|counterexample|counter[-\s]example|контрпример|prior[-\s]finding|relates[-\s]to|предыдущее[-\s]замечание)(?:\*\*)?\s*:\s*(.+?)\s*$`)
)

var genericAmbiguousTitleWords = map[string]bool{
	"bug": true, "bugs": true, "fix": true, "issue": true, "issues": true,
	"error": true, "errors": true, "problem": true, "defect": true, "warning": true,
	"finding": true, "review": true, "code": true, "test": true, "check": true,
	"other": true, "general": true, "misc": true, "unknown": true, "none": true,
	"ошибка": true, "проблема": true, "дефект": true, "баг": true, "замечание": true,
	"общее": true, "разное": true, "неизвестно": true,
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
		if isAllDigits(w) {
			continue
		}
		meaningful++
	}
	return norm, meaningful
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func boundUTF8Bytes(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return strings.TrimSpace(s[:n])
}

func cleanStructuredLabelValue(raw string, maxBytes int) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`*")
	s = strings.TrimSpace(s)
	return boundUTF8Bytes(s, maxBytes)
}

var operatorNormTokens = map[string]bool{
	"oplt": true, "opgt": true, "ople": true, "opge": true, "opne": true, "opeq": true,
}

var operatorReplacer = strings.NewReplacer(
	"<=", " ople ",
	">=", " opge ",
	"!=", " opne ",
	"<>", " opne ",
	"==", " opeq ",
	"<", " oplt ",
	">", " opgt ",
	"=", " opeq ",
)

// NormalizeCauseIdentifier canonicalizes one grounded cause component
// (criterion, mechanism, or verifiable effect) and reports whether it is
// concrete enough for grounded v2 matching (rejecting empty or generic tokens).
// Comparison operators (<, <=, >, >=, !=, ==, =) are preserved as canonical
// tokens so opposite conditions (e.g. "count < 2" vs "count > 2") never collide.
func NormalizeCauseIdentifier(raw string) (string, bool) {
	trimmed := cleanStructuredLabelValue(raw, 512)
	if trimmed == "" {
		return "", false
	}
	s := reCauseHexSHA.ReplaceAllString(trimmed, " ")
	s = reCauseLineRef.ReplaceAllString(s, " ")
	s = reCauseRoundRef.ReplaceAllString(s, " ")
	s = operatorReplacer.Replace(s)
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		} else {
			b.WriteByte(' ')
		}
	}
	norm := strings.TrimSpace(reCauseSpaceNorm.ReplaceAllString(b.String(), " "))
	if norm == "" {
		return "", false
	}
	words := strings.Fields(norm)
	meaningfulAlpha := 0
	hasDigit := false
	for _, w := range words {
		if isAllDigits(w) {
			hasDigit = true
			continue
		}
		if len([]rune(w)) < 2 || genericAmbiguousTitleWords[w] || operatorNormTokens[w] {
			continue
		}
		meaningfulAlpha++
	}
	if meaningfulAlpha >= 2 {
		return norm, true
	}
	// Accept compact structured rule IDs such as "AC-1", "CRIT_02", "INV-3"
	// where raw is a single canonical identifier containing a separator and
	// at least one non-generic alpha token plus a digit.
	if meaningfulAlpha == 1 && hasDigit && reStructuredID.MatchString(trimmed) &&
		strings.ContainsAny(trimmed, "_-.:/") {
		return norm, true
	}
	return norm, false
}

// ComputeFindingCauseKeyV1 computes Artel's legacy v1 heuristic cause key from
// normalized relative path and title. Retained only for historical records and
// non-gating uncertain hints; it NEVER proves an MVP repeat-stop on its own.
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

// ComputeFindingCauseKeyV2 computes Artel's grounded v2 cause key from a
// concrete (criterion, mechanism, effect) triple. File path, line number,
// title, source order, lenses, and specific control/counterexample strings are
// excluded so reworded/relocated repeats of the same invariant still match
// while distinct defects in the same file never collide.
func ComputeFindingCauseKeyV2(criterion, mechanism, effect string) (string, string) {
	normCrit, okCrit := NormalizeCauseIdentifier(criterion)
	normMech, okMech := NormalizeCauseIdentifier(mechanism)
	normEff, okEff := NormalizeCauseIdentifier(effect)
	if !okCrit || !okMech || !okEff {
		return "", ""
	}
	sum := sha256.Sum256([]byte(FindingFingerprintVersionV2 + "\x00" + normCrit + "\x00" + normMech + "\x00" + normEff))
	return FindingFingerprintVersionV2 + ":" + hex.EncodeToString(sum[:8]), FindingFingerprintVersionV2
}

// ComputeCoordinatorLinkCauseKey derives a deterministic v2 key for a
// validated coordinator evidence link bound to (criterion, mechanism[, effect]).
func ComputeCoordinatorLinkCauseKey(criterion, mechanism, effect string) string {
	normCrit, okCrit := NormalizeCauseIdentifier(criterion)
	normMech, okMech := NormalizeCauseIdentifier(mechanism)
	if !okCrit || !okMech {
		return ""
	}
	normEff, okEff := NormalizeCauseIdentifier(effect)
	payload := FindingFingerprintVersionV2 + "-coord\x00" + normCrit + "\x00" + normMech
	if okEff {
		payload += "\x00" + normEff
	}
	sum := sha256.Sum256([]byte(payload))
	return FindingFingerprintVersionV2 + ":" + hex.EncodeToString(sum[:8])
}

type structuredFieldTracker struct {
	critConflict bool
	mechConflict bool
	effConflict  bool
}

func assignStructuredCauseField(dst *string, conflict *bool, val string) {
	if *conflict {
		return
	}
	if *dst == "" {
		*dst = val
		return
	}
	prevNorm, _ := NormalizeCauseIdentifier(*dst)
	newNorm, _ := NormalizeCauseIdentifier(val)
	if prevNorm != newNorm {
		*conflict = true
		*dst = ""
	}
}

func scanStructuredCauseLines(text string, dst *FindingCauseEvidence, tracker *structuredFieldTracker) {
	if strings.TrimSpace(text) == "" {
		return
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		m := reStructuredLine.FindStringSubmatch(line)
		if len(m) != 3 {
			continue
		}
		label := strings.ToLower(strings.TrimSpace(m[1]))
		val := cleanStructuredLabelValue(m[2], 512)
		if val == "" {
			continue
		}
		switch label {
		case "criterion", "criteria", "критерий":
			assignStructuredCauseField(&dst.Criterion, &tracker.critConflict, val)
		case "mechanism", "rule", "механизм", "правило":
			assignStructuredCauseField(&dst.Mechanism, &tracker.mechConflict, val)
		case "effect", "consequence", "эффект", "следствие":
			assignStructuredCauseField(&dst.Effect, &tracker.effConflict, val)
		case "control", "control-case", "control case", "контроль":
			if dst.ControlCase == "" {
				dst.ControlCase = val
			}
		case "counterexample", "counter-example", "контрпример":
			if dst.Counterexample == "" {
				dst.Counterexample = val
			}
		case "prior-finding", "prior finding", "relates-to", "предыдущее-замечание":
			if dst.PriorFindingRef == "" {
				dst.PriorFindingRef = boundUTF8Bytes(val, 200)
			}
		}
	}
}

// ExtractFindingCauseEvidence deterministically extracts structured cause
// fields from explicit fields on f or strict line-anchored labels inside
// f.Body / f.Reason. Conflicting duplicate Criterion/Mechanism/Effect labels
// invalidate that field and mark Ambiguous=true so ambiguous evidence never
// drives automatic repeat matching.
func ExtractFindingCauseEvidence(f RequestReviewFinding) FindingCauseEvidence {
	ev := FindingCauseEvidence{
		Criterion:      cleanStructuredLabelValue(f.Criterion, 512),
		Mechanism:      cleanStructuredLabelValue(f.Mechanism, 512),
		Effect:         cleanStructuredLabelValue(f.Effect, 512),
		ControlCase:    cleanStructuredLabelValue(f.ControlCase, 512),
		Counterexample: cleanStructuredLabelValue(f.Counterexample, 512),
	}
	var tracker structuredFieldTracker
	scanStructuredCauseLines(f.Body, &ev, &tracker)
	scanStructuredCauseLines(f.Reason, &ev, &tracker)
	if tracker.critConflict || tracker.mechConflict || tracker.effConflict {
		ev.Ambiguous = true
	}
	return ev
}

func (e FindingCauseEvidence) hasAnyStructuredCauseField() bool {
	return e.Ambiguous || e.Criterion != "" || e.Mechanism != "" || e.Effect != ""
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
// review fields come natively from external revmux JSON vs Artel analysis.
func BuildReviewContractBoundary(findingsTruncated bool) *ReviewContractBoundary {
	return &ReviewContractBoundary{
		ExternalRevmuxSchema: "revmux_json_v1",
		NativeFields: []string{
			"severity", "file", "line", "end_line", "title", "body", "fix",
			"verdict", "reason", "sources", "lenses", "gate_passed", "gating_count",
		},
		HeuristicFields: []string{
			"classification", "surface", "evidence_mode", "cause_key", "lineage",
			"criterion", "mechanism", "effect", "proof_basis", "cause_groups", "uncertain_links",
		},
		GateAuthoritative: true,
		FindingsTruncated: findingsTruncated,
	}
}

// CardReviewRepeatMatch describes proven overlapping blocking causes between
// two consecutive verified failed review rounds on distinct result versions.
type CardReviewRepeatMatch struct {
	PriorReviewID      string
	PriorResultVersion int64
	PriorHeadRevision  string
	FingerprintVersion string
	ProofBasis         string
	CauseKeys          []string
	CauseSummary       string
	Criterion          string
	Mechanism          string
	Effect             string
	ControlCase        string
	Counterexample     string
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

// AnnotateCardReview populates deterministic Artel-side finding annotations,
// intra-round cause groups, compact uncertain links, prior-round lineage, and
// explicit ContractBoundary metadata on rv without ever altering revmux's
// authoritative gate_passed / gating_count verdict.
func AnnotateCardReview(rv *CardReview, priorReviews []CardReview) *CardReviewRepeatMatch {
	return AnnotateCardReviewWithLinks(rv, priorReviews, nil)
}

func formatRepeatCauseSummary(matches []CardReviewRepeatFindingMatch) string {
	if len(matches) == 0 {
		return ""
	}
	first := matches[0]
	label := ""
	if first.Criterion != "" && first.Mechanism != "" {
		label = first.Criterion + " / " + first.Mechanism
		if first.Effect != "" {
			label += " (" + first.Effect + ")"
		}
	} else {
		label = first.Title
		if first.File != "" && label != "" {
			label = first.File + ": " + label
		} else if label == "" {
			label = first.File
		}
	}
	prefix := "grounded repeat"
	if first.ProofBasis == RepeatProofBasisCoordinatorEvidenceLink {
		prefix = "coordinator-linked repeat"
	}
	if len(matches) == 1 {
		return fmt.Sprintf("%s (%s): %s", prefix, first.CauseKey, label)
	}
	return fmt.Sprintf("%s (%d causes, e.g. %s: %s)", prefix, len(matches), first.CauseKey, label)
}

func appendUniqueString(list []string, val string) []string {
	val = strings.TrimSpace(val)
	if val == "" || slices.Contains(list, val) {
		return list
	}
	return append(list, val)
}
