package domain

import (
	"fmt"
	"slices"
	"strings"
)

type priorGatingEntry struct {
	finding  RequestReviewFinding
	evidence FindingCauseEvidence
	v2Key    string
	v1Key    string
	cmKey    string
	normEff  string
}

type priorGatingIndex struct {
	reviewID   string
	byV2Key    map[string][]priorGatingEntry
	byID       map[string]priorGatingEntry
	byCritMech map[string][]priorGatingEntry
	byV1Key    map[string][]priorGatingEntry
}

func critMechKey(criterion, mechanism string) (string, bool) {
	nc, okC := NormalizeCauseIdentifier(criterion)
	nm, okM := NormalizeCauseIdentifier(mechanism)
	if !okC || !okM {
		return "", false
	}
	return nc + "\x00" + nm, true
}

func buildPriorGatingIndex(rv *CardReview) priorGatingIndex {
	idx := priorGatingIndex{
		byV2Key:    make(map[string][]priorGatingEntry),
		byID:       make(map[string]priorGatingEntry),
		byCritMech: make(map[string][]priorGatingEntry),
		byV1Key:    make(map[string][]priorGatingEntry),
	}
	if rv == nil {
		return idx
	}
	idx.reviewID = rv.ID
	for _, f := range rv.Findings {
		if !isGatingSeverity(f.Severity) {
			continue
		}
		ev := ExtractFindingCauseEvidence(f)
		v2Key, _ := ComputeFindingCauseKeyV2(ev.Criterion, ev.Mechanism, ev.Effect)
		v1Key := ""
		if !ev.hasAnyStructuredCauseField() {
			if f.FingerprintVersion == FindingFingerprintVersionV1 && f.CauseKey != "" {
				v1Key = f.CauseKey
			} else {
				v1Key, _ = ComputeFindingCauseKeyV1(f.File, f.Title)
			}
		}
		cmKey, _ := critMechKey(ev.Criterion, ev.Mechanism)
		normEff, _ := NormalizeCauseIdentifier(ev.Effect)
		entry := priorGatingEntry{
			finding:  f,
			evidence: ev,
			v2Key:    v2Key,
			v1Key:    v1Key,
			cmKey:    cmKey,
			normEff:  normEff,
		}
		if v2Key != "" {
			idx.byV2Key[v2Key] = append(idx.byV2Key[v2Key], entry)
		}
		if f.ID != "" {
			if _, exists := idx.byID[f.ID]; !exists {
				idx.byID[f.ID] = entry
			}
		}
		if cmKey != "" {
			idx.byCritMech[cmKey] = append(idx.byCritMech[cmKey], entry)
		}
		if v1Key != "" {
			idx.byV1Key[v1Key] = append(idx.byV1Key[v1Key], entry)
		}
	}
	return idx
}

func coordinatorLinkEffectContradicts(lnkNormEff string, lnkHasEff bool, priorNormEff, evNormEff string, evHasEff bool) bool {
	if lnkHasEff && evHasEff && lnkNormEff != evNormEff {
		return true
	}
	if priorNormEff != "" && evHasEff && priorNormEff != evNormEff {
		return true
	}
	return false
}

func coordinatorLinkCorroboratedByFinding(
	lnk CardReworkCauseLink,
	prior priorGatingEntry,
	ev FindingCauseEvidence,
) bool {
	if ev.Ambiguous || prior.evidence.Ambiguous {
		return false
	}
	lnkCM, okCM := critMechKey(lnk.Criterion, lnk.Mechanism)
	if !okCM {
		return false
	}
	// Verify link does not contradict prior finding's own structured cause.
	if prior.cmKey != "" && prior.cmKey != lnkCM {
		return false
	}
	lnkNormCrit, _ := NormalizeCauseIdentifier(lnk.Criterion)
	lnkNormMech, _ := NormalizeCauseIdentifier(lnk.Mechanism)
	lnkNormEff, lnkHasEff := NormalizeCauseIdentifier(lnk.Effect)
	evNormCrit, evHasCrit := NormalizeCauseIdentifier(ev.Criterion)
	evNormMech, evHasMech := NormalizeCauseIdentifier(ev.Mechanism)
	evNormEff, evHasEff := NormalizeCauseIdentifier(ev.Effect)

	if coordinatorLinkEffectContradicts(lnkNormEff, lnkHasEff, prior.normEff, evNormEff, evHasEff) {
		return false
	}

	// Path A: current finding carries matching grounded (criterion, mechanism)
	// without contradicting a pinned link or prior finding effect.
	if evHasCrit && evHasMech && evNormCrit == lnkNormCrit && evNormMech == lnkNormMech {
		return true
	}
	// Path B: current finding explicitly references the coordinator-pinned
	// prior finding ID and does not contradict criterion, mechanism, or effect.
	if ev.PriorFindingRef != "" && ev.PriorFindingRef == lnk.PriorFindingID {
		if evHasCrit && evNormCrit != lnkNormCrit {
			return false
		}
		if evHasMech && evNormMech != lnkNormMech {
			return false
		}
		return true
	}
	return false
}

func matchCoordinatorLink(
	links []CardReworkCauseLink,
	priorIdx priorGatingIndex,
	ev FindingCauseEvidence,
) (CardReworkCauseLink, priorGatingEntry, string, bool) {
	if len(links) == 0 || priorIdx.reviewID == "" {
		return CardReworkCauseLink{}, priorGatingEntry{}, "", false
	}
	for _, lnk := range links {
		if lnk.PriorReviewID != priorIdx.reviewID {
			continue
		}
		prior, ok := priorIdx.byID[lnk.PriorFindingID]
		if !ok {
			continue
		}
		if !coordinatorLinkCorroboratedByFinding(lnk, prior, ev) {
			continue
		}
		key := ComputeCoordinatorLinkCauseKey(lnk.Criterion, lnk.Mechanism, lnk.Effect)
		if key == "" {
			continue
		}
		return lnk, prior, key, true
	}
	return CardReworkCauseLink{}, priorGatingEntry{}, "", false
}

type evaluatedGatingFinding struct {
	index           int
	evidence        FindingCauseEvidence
	groupKey        string
	proofBasis      string
	criterion       string
	mechanism       string
	effect          string
	cmKey           string
	normEff         string
	priorFindingIDs []string
	repeated        bool
}

func collectCrossRoundUncertainLinks(
	f RequestReviewFinding,
	ev FindingCauseEvidence,
	cmKey, normEff string,
	priorIdx priorGatingIndex,
	seen map[string]bool,
	out *[]CardReviewUncertainLink,
) {
	add := func(link CardReviewUncertainLink) {
		k := link.Scope + "\x00" + link.Basis + "\x00" + link.FindingID + "\x00" + link.RelatedFindingID
		if seen[k] {
			return
		}
		seen[k] = true
		*out = append(*out, link)
	}
	if cmKey != "" {
		for _, prev := range priorIdx.byCritMech[cmKey] {
			if prev.normEff != "" && normEff != "" && prev.normEff != normEff {
				add(CardReviewUncertainLink{
					Basis:            UncertainLinkBasisCriterionMechanismEffectMismatch,
					Scope:            UncertainLinkScopeCrossRound,
					FindingID:        f.ID,
					RelatedFindingID: prev.finding.ID,
					RelatedReviewID:  priorIdx.reviewID,
					Criterion:        ev.Criterion,
					Mechanism:        ev.Mechanism,
					Summary:          "same criterion and mechanism as prior round, but observable effect differs; review manually before treating as repeat",
				})
				return
			}
		}
	}
	if ev.PriorFindingRef != "" {
		if prev, ok := priorIdx.byID[ev.PriorFindingRef]; ok {
			add(CardReviewUncertainLink{
				Basis:            UncertainLinkBasisUnverifiedPriorFindingRef,
				Scope:            UncertainLinkScopeCrossRound,
				FindingID:        f.ID,
				RelatedFindingID: prev.finding.ID,
				RelatedReviewID:  priorIdx.reviewID,
				Criterion:        ev.Criterion,
				Mechanism:        ev.Mechanism,
				Summary:          "finding cites prior round finding without matching grounded (criterion, mechanism, effect) or coordinator link",
			})
			return
		}
	}
	if f.FingerprintVersion == FindingFingerprintVersionV1 && f.CauseKey != "" {
		if prevs := priorIdx.byV1Key[f.CauseKey]; len(prevs) > 0 {
			add(CardReviewUncertainLink{
				Basis:            UncertainLinkBasisHeuristicFileTitleV1,
				Scope:            UncertainLinkScopeCrossRound,
				FindingID:        f.ID,
				RelatedFindingID: prevs[0].finding.ID,
				RelatedReviewID:  priorIdx.reviewID,
				Summary:          "file and title resemble prior round without grounded (criterion, mechanism, effect) or coordinator link; not a proven repeat",
			})
		}
	}
}

func collectIntraRoundUncertainLinks(
	rv *CardReview,
	evaluated []evaluatedGatingFinding,
	seen map[string]bool,
	out *[]CardReviewUncertainLink,
) {
	byCM := make(map[string][]evaluatedGatingFinding)
	for _, ev := range evaluated {
		if ev.cmKey != "" && ev.normEff != "" {
			byCM[ev.cmKey] = append(byCM[ev.cmKey], ev)
		}
	}
	for _, list := range byCM {
		if len(list) < 2 {
			continue
		}
		first := list[0]
		for _, other := range list[1:] {
			if other.normEff == first.normEff {
				continue
			}
			fA := rv.Findings[first.index]
			fB := rv.Findings[other.index]
			k := UncertainLinkScopeIntraRound + "\x00" + UncertainLinkBasisCriterionMechanismEffectMismatch + "\x00" + fA.ID + "\x00" + fB.ID
			if seen[k] {
				continue
			}
			seen[k] = true
			*out = append(*out, CardReviewUncertainLink{
				Basis:            UncertainLinkBasisCriterionMechanismEffectMismatch,
				Scope:            UncertainLinkScopeIntraRound,
				FindingID:        fB.ID,
				RelatedFindingID: fA.ID,
				RelatedReviewID:  rv.ID,
				Criterion:        other.criterion,
				Mechanism:        other.mechanism,
				Summary:          "same criterion and mechanism within round with distinct observable effects; kept separate for review",
			})
		}
	}
}

func mergeIntoCauseGroup(g *CardReviewCauseGroup, f RequestReviewFinding, ev evaluatedGatingFinding) {
	g.FindingIDs = appendUniqueString(g.FindingIDs, f.ID)
	for _, pid := range ev.priorFindingIDs {
		g.PriorFindingIDs = appendUniqueString(g.PriorFindingIDs, pid)
	}
	g.Files = appendUniqueString(g.Files, NormalizeFindingPath(f.File))
	g.Titles = appendUniqueString(g.Titles, strings.TrimSpace(f.Title))
	if g.ControlCase == "" {
		g.ControlCase = ev.evidence.ControlCase
	}
	if g.Counterexample == "" {
		g.Counterexample = ev.evidence.Counterexample
	}
	if ev.repeated {
		g.Lineage = FindingLineageRepeated
	}
}

func firstOrEmpty(list []string) string {
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

func buildRepeatMatchesFromGroups(groups []CardReviewCauseGroup) ([]CardReviewRepeatFindingMatch, []string) {
	var (
		matches  []CardReviewRepeatFindingMatch
		seenKeys []string
	)
	for _, g := range groups {
		if g.Lineage != FindingLineageRepeated || g.CauseKey == "" {
			continue
		}
		seenKeys = appendUniqueString(seenKeys, g.CauseKey)
		matches = append(matches, CardReviewRepeatFindingMatch{
			FindingID:       firstOrEmpty(g.FindingIDs),
			FindingIDs:      slices.Clone(g.FindingIDs),
			PriorFindingID:  firstOrEmpty(g.PriorFindingIDs),
			PriorFindingIDs: slices.Clone(g.PriorFindingIDs),
			File:            firstOrEmpty(g.Files),
			Title:           firstOrEmpty(g.Titles),
			CauseKey:        g.CauseKey,
			ProofBasis:      g.ProofBasis,
			Criterion:       g.Criterion,
			Mechanism:       g.Mechanism,
			Effect:          g.Effect,
			ControlCase:     g.ControlCase,
			Counterexample:  g.Counterexample,
		})
	}
	slices.Sort(seenKeys)
	return matches, seenKeys
}

func buildCauseGroupsAndMatches(
	rv *CardReview,
	evaluated []evaluatedGatingFinding,
) ([]CardReviewCauseGroup, []CardReviewRepeatFindingMatch, []string) {
	if len(evaluated) == 0 {
		return nil, nil, nil
	}
	var groups []CardReviewCauseGroup
	groupIdxByKey := make(map[string]int)

	for _, ev := range evaluated {
		f := rv.Findings[ev.index]
		canMerge := ev.groupKey != "" && (f.FingerprintVersion == FindingFingerprintVersionV2 || ev.proofBasis == RepeatProofBasisCoordinatorEvidenceLink)
		if canMerge {
			if idx, exists := groupIdxByKey[ev.groupKey]; exists {
				mergeIntoCauseGroup(&groups[idx], f, ev)
				continue
			}
		}
		lineage := FindingLineageNew
		if ev.repeated {
			lineage = FindingLineageRepeated
		}
		g := CardReviewCauseGroup{
			CauseKey:           ev.groupKey,
			FingerprintVersion: f.FingerprintVersion,
			ProofBasis:         ev.proofBasis,
			Criterion:          ev.criterion,
			Mechanism:          ev.mechanism,
			Effect:             ev.effect,
			Lineage:            lineage,
			FindingIDs:         appendUniqueString(nil, f.ID),
			PriorFindingIDs:    slices.Clone(ev.priorFindingIDs),
			Files:              appendUniqueString(nil, NormalizeFindingPath(f.File)),
			Titles:             appendUniqueString(nil, strings.TrimSpace(f.Title)),
			ControlCase:        ev.evidence.ControlCase,
			Counterexample:     ev.evidence.Counterexample,
		}
		if g.FindingIDs == nil {
			g.FindingIDs = []string{}
		}
		if canMerge {
			groupIdxByKey[ev.groupKey] = len(groups)
		}
		groups = append(groups, g)
	}
	matches, seenKeys := buildRepeatMatchesFromGroups(groups)
	return groups, matches, seenKeys
}

func populateFindingCauseFields(f *RequestReviewFinding) (FindingCauseEvidence, string, string) {
	f.Classification = ClassifyFindingCategory(*f)
	f.Surface = ClassifyFindingSurface(f.File)
	f.EvidenceMode = ClassifyFindingEvidenceMode(*f)

	ev := ExtractFindingCauseEvidence(*f)
	f.Criterion = ev.Criterion
	f.Mechanism = ev.Mechanism
	f.Effect = ev.Effect
	f.ControlCase = ev.ControlCase
	f.Counterexample = ev.Counterexample
	f.ProofBasis = ""
	f.PriorReviewID = ""
	f.PriorFindingID = ""

	v2Key, v2Ver := ComputeFindingCauseKeyV2(ev.Criterion, ev.Mechanism, ev.Effect)
	switch {
	case v2Key != "":
		f.CauseKey = v2Key
		f.FingerprintVersion = v2Ver
		f.ProofBasis = RepeatProofBasisCriterionMechanismEffect
	case ev.hasAnyStructuredCauseField():
		// Partial structured cause metadata MUST NOT fall back to v1 (file, title)
		// because a shared filename/title with a different mechanism is a distinct defect.
		f.CauseKey = ""
		f.FingerprintVersion = ""
	default:
		v1Key, v1Ver := ComputeFindingCauseKeyV1(f.File, f.Title)
		f.CauseKey = v1Key
		f.FingerprintVersion = v1Ver
	}
	cmKey, _ := critMechKey(ev.Criterion, ev.Mechanism)
	normEff, _ := NormalizeCauseIdentifier(ev.Effect)
	return ev, cmKey, normEff
}

func applyCoordinatorLinkMatch(
	f *RequestReviewFinding,
	evalItem *evaluatedGatingFinding,
	prevReviewID string,
	lnk CardReworkCauseLink,
	prior priorGatingEntry,
	linkKey string,
) {
	f.Lineage = FindingLineageRepeated
	f.PriorReviewID = prevReviewID
	f.PriorFindingID = prior.finding.ID
	f.ProofBasis = RepeatProofBasisCoordinatorEvidenceLink
	if f.CauseKey == "" || f.FingerprintVersion != FindingFingerprintVersionV2 {
		f.CauseKey = linkKey
		f.FingerprintVersion = FindingFingerprintVersionV2
	}
	if f.Criterion == "" {
		f.Criterion = lnk.Criterion
	}
	if f.Mechanism == "" {
		f.Mechanism = lnk.Mechanism
	}
	if f.Effect == "" {
		f.Effect = lnk.Effect
	}
	evalItem.repeated = true
	evalItem.groupKey = f.CauseKey
	evalItem.proofBasis = RepeatProofBasisCoordinatorEvidenceLink
	evalItem.criterion = f.Criterion
	evalItem.mechanism = f.Mechanism
	evalItem.effect = f.Effect
	evalItem.priorFindingIDs = appendUniqueString(nil, prior.finding.ID)
}

func evaluateSingleGatingFinding(
	idx int,
	f *RequestReviewFinding,
	ev FindingCauseEvidence,
	cmKey, normEff string,
	hasPrev bool,
	priorIdx priorGatingIndex,
	coordLinks []CardReworkCauseLink,
	seenUncertain map[string]bool,
	uncertainLinks *[]CardReviewUncertainLink,
) evaluatedGatingFinding {
	evalItem := evaluatedGatingFinding{
		index:      idx,
		evidence:   ev,
		groupKey:   f.CauseKey,
		proofBasis: f.ProofBasis,
		criterion:  ev.Criterion,
		mechanism:  ev.Mechanism,
		effect:     ev.Effect,
		cmKey:      cmKey,
		normEff:    normEff,
	}
	if !hasPrev {
		return evalItem
	}
	if f.FingerprintVersion == FindingFingerprintVersionV2 && f.CauseKey != "" {
		if prevs := priorIdx.byV2Key[f.CauseKey]; len(prevs) > 0 {
			f.Lineage = FindingLineageRepeated
			f.PriorReviewID = priorIdx.reviewID
			f.PriorFindingID = prevs[0].finding.ID
			evalItem.repeated = true
			for _, p := range prevs {
				evalItem.priorFindingIDs = appendUniqueString(evalItem.priorFindingIDs, p.finding.ID)
			}
			return evalItem
		}
	}
	if lnk, prior, linkKey, ok := matchCoordinatorLink(coordLinks, priorIdx, ev); ok {
		applyCoordinatorLinkMatch(f, &evalItem, priorIdx.reviewID, lnk, prior, linkKey)
		return evalItem
	}
	collectCrossRoundUncertainLinks(*f, ev, cmKey, normEff, priorIdx, seenUncertain, uncertainLinks)
	return evalItem
}

func fillRepeatControlAndCounterexample(first CardReviewRepeatFindingMatch, priorIdx priorGatingIndex) (string, string) {
	controlCase := first.ControlCase
	counterexample := first.Counterexample
	if controlCase != "" && counterexample != "" {
		return controlCase, counterexample
	}
	for _, pid := range first.PriorFindingIDs {
		if p, ok := priorIdx.byID[pid]; ok {
			if controlCase == "" {
				controlCase = p.evidence.ControlCase
			}
			if counterexample == "" {
				counterexample = p.evidence.Counterexample
			}
		}
	}
	return controlCase, counterexample
}

// AnnotateCardReviewWithLinks annotates rv using grounded v2 (criterion,
// mechanism, effect) triples and optional validated coordinator prior-evidence
// links. Raw Findings, GatingCount, and GatePassed are never modified.
func AnnotateCardReviewWithLinks(
	rv *CardReview,
	priorReviews []CardReview,
	coordLinks []CardReworkCauseLink,
) *CardReviewRepeatMatch {
	if rv == nil {
		return nil
	}
	if rv.State == RequestReviewPassed || rv.State == RequestReviewFailed || rv.State == RequestReviewDegraded {
		rv.ContractBoundary = BuildReviewContractBoundary(rv.FindingsTruncated)
	}
	prevFailed, hasPrev := findPreviousVerifiedFailedRound(priorReviews, rv.ResultVersion)
	priorIdx := buildPriorGatingIndex(prevFailed)

	var (
		evaluated      []evaluatedGatingFinding
		uncertainLinks []CardReviewUncertainLink
		seenUncertain  = make(map[string]bool)
	)
	for i := range rv.Findings {
		f := &rv.Findings[i]
		ev, cmKey, normEff := populateFindingCauseFields(f)
		f.Lineage = FindingLineageNew
		if !isGatingSeverity(f.Severity) {
			continue
		}
		evaluated = append(evaluated, evaluateSingleGatingFinding(
			i, f, ev, cmKey, normEff, hasPrev, priorIdx, coordLinks, seenUncertain, &uncertainLinks,
		))
	}

	collectIntraRoundUncertainLinks(rv, evaluated, seenUncertain, &uncertainLinks)
	groups, matches, seenKeys := buildCauseGroupsAndMatches(rv, evaluated)
	rv.CauseGroups = groups
	rv.UncertainLinks = uncertainLinks

	if rv.State != RequestReviewFailed || !hasPrev || len(matches) == 0 {
		return nil
	}
	first := matches[0]
	controlCase, counterexample := fillRepeatControlAndCounterexample(first, priorIdx)
	return &CardReviewRepeatMatch{
		PriorReviewID:      prevFailed.ID,
		PriorResultVersion: prevFailed.ResultVersion,
		PriorHeadRevision:  prevFailed.HeadRevision,
		FingerprintVersion: FindingFingerprintVersionV2,
		ProofBasis:         first.ProofBasis,
		CauseKeys:          seenKeys,
		CauseSummary:       formatRepeatCauseSummary(matches),
		Criterion:          first.Criterion,
		Mechanism:          first.Mechanism,
		Effect:             first.Effect,
		ControlCase:        controlCase,
		Counterexample:     counterexample,
		MatchedFindings:    matches,
	}
}

// FormatUncertainLinkNotice returns a concise human-readable summary of
// uncertain links surfaced on a review round.
func FormatUncertainLinkNotice(links []CardReviewUncertainLink) string {
	if len(links) == 0 {
		return ""
	}
	return fmt.Sprintf("%d uncertain cause link(s) flagged for review (not declared proven repeat)", len(links))
}
