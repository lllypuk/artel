package efficiency

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SanitizeDiagnostic strips control characters and ANSI escape sequences from
// user-derived diagnostics before printing to a terminal stderr/stdout stream.
func SanitizeDiagnostic(raw string) string {
	return sanitizeInline(raw)
}

var markdownProseEscaper = strings.NewReplacer(
	`\`, `\\`,
	"`", "\\`",
	"*", `\*`,
	"_", `\_`,
	"[", `\[`,
	"]", `\]`,
	"<", `&lt;`,
	">", `&gt;`,
	"|", `\|`,
	"!", `\!`,
	"#", `\#`,
)

func escapeMarkdownProse(raw string) string {
	return markdownProseEscaper.Replace(sanitizeInline(raw))
}

func markdownCodeSpan(raw string) string {
	clean := sanitizeInline(raw)
	// Avoid breaking Markdown tables when placed inside a table cell.
	clean = strings.ReplaceAll(clean, "|", `\|`)
	maxRun := 0
	curRun := 0
	for _, r := range clean {
		if r == '`' {
			curRun++
			if curRun > maxRun {
				maxRun = curRun
			}
		} else {
			curRun = 0
		}
	}
	fence := strings.Repeat("`", maxRun+1)
	if strings.HasPrefix(clean, "`") || strings.HasSuffix(clean, "`") || strings.HasPrefix(clean, " ") || strings.HasSuffix(clean, " ") {
		return fence + " " + clean + " " + fence
	}
	return fence + clean + fence
}

// FormatPilotJSON marshals a PilotReport as indented deterministic JSON.
func FormatPilotJSON(report *PilotReport) ([]byte, error) {
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// FormatPilotText renders a human-readable plain-text summary of a PilotReport.
func FormatPilotText(report *PilotReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Token Utility Pilot: %s (%s)\n", sanitizeInline(report.Title), sanitizeInline(report.PilotID))
	fmt.Fprintf(&b, "Decision: %s | economy_claim_allowed=%t | rule_change_authorized=%t | stop_triggered=%t\n",
		sanitizeInline(report.Decision), report.EconomyClaimAllowed, report.RuleChangeAuthorized, report.StopTriggered)
	fmt.Fprintf(&b, "Summary: %s\n", sanitizeInline(report.Criteria.Summary))
	fmt.Fprintf(&b, "Invariants: project=%s coord=%s dev=%s review=%s check_order=%s max_rounds=%d\n",
		sanitizeInline(report.Invariants.Project), sanitizeInline(report.Invariants.CoordinatorProfile),
		sanitizeInline(report.Invariants.DeveloperProfile), sanitizeInline(report.Invariants.ReviewProfile),
		sanitizeInline(report.Invariants.CheckOrderMode), report.Invariants.MaxReviewRounds)

	writePilotArmText(&b, report.Baseline)
	writePilotArmText(&b, report.SelfCheck)

	b.WriteString("\nPairs:\n")
	for _, p := range report.Pairs {
		fmt.Fprintf(&b, "  - pair %d (%s vs %s) [%s] improved=%s: %s\n",
			p.PairID, sanitizeInline(p.BaselineGoalID), sanitizeInline(p.SelfCheckGoalID),
			sanitizeInline(p.ComparisonMode), fmtOptBool(p.SelfCheckImproved), sanitizeInline(p.Detail))
	}
	if len(report.CostComparison) > 0 {
		b.WriteString("\nCost Comparison (separate from tokens):\n")
		for _, c := range report.CostComparison {
			fmt.Fprintf(&b, "  - %s: baseline_per_accepted=%s self_check_per_accepted=%s confirmed=%s",
				sanitizeInline(c.Currency), fmtOptFloat(c.BaselinePerAccepted), fmtOptFloat(c.SelfCheckPerAccepted), fmtOptBool(c.MonetarySavingsConfirmed))
			if c.CompletenessNote != "" {
				fmt.Fprintf(&b, " (%s)", sanitizeInline(c.CompletenessNote))
			}
			b.WriteByte('\n')
		}
	}
	writePilotListSection(&b, "Stop Signals", report.StopSignals)
	writePilotListSection(&b, "Protocol Violations", report.ProtocolViolations)
	writePilotListSection(&b, "Completeness Gaps", report.CompletenessGaps)
	if len(report.AdvisorySizeSignals) > 0 {
		b.WriteString("\nAdvisory Size Signals (advisory_only=true; never auto-reject):\n")
		for _, s := range report.AdvisorySizeSignals {
			fmt.Fprintf(&b, "  - pair %d %s (%s): %s observed=%s threshold=%s\n",
				s.PairID, sanitizeInline(s.GoalID), sanitizeInline(s.Arm),
				sanitizeInline(s.Signal), sanitizeInline(s.Observed), sanitizeInline(s.Threshold))
		}
	}
	return b.String()
}

// FormatPilotMarkdown renders a Markdown report for a PilotReport with escaped prose
// and safe code spans so manifest strings cannot inject active Markdown or HTML.
func FormatPilotMarkdown(report *PilotReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Token Utility Pilot: %s (%s)\n\n", escapeMarkdownProse(report.Title), markdownCodeSpan(report.PilotID))
	fmt.Fprintf(&b, "- **Decision:** %s (`economy_claim_allowed=%t`, `rule_change_authorized=%t`, `stop_triggered=%t`)\n",
		markdownCodeSpan(report.Decision), report.EconomyClaimAllowed, report.RuleChangeAuthorized, report.StopTriggered)
	fmt.Fprintf(&b, "- **Summary:** %s\n", escapeMarkdownProse(report.Criteria.Summary))
	fmt.Fprintf(&b, "- **Invariants:** project %s, coordinator %s, developer %s, review %s, check order %s, max review rounds `%d`\n\n",
		markdownCodeSpan(report.Invariants.Project), markdownCodeSpan(report.Invariants.CoordinatorProfile),
		markdownCodeSpan(report.Invariants.DeveloperProfile), markdownCodeSpan(report.Invariants.ReviewProfile),
		markdownCodeSpan(report.Invariants.CheckOrderMode), report.Invariants.MaxReviewRounds)

	b.WriteString("## Arm Comparison\n\n")
	b.WriteString("| Arm | Accepted / Total | Autonomous | Tokens / Accepted | Uncached Input / Accepted | Total Tokens | Owner Manual (ms) | Total Time (ms) | Repeats / Returns |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |\n")
	for _, arm := range []PilotArmSummary{report.Baseline, report.SelfCheck} {
		fmt.Fprintf(&b, "| %s | %d / %d | %d | %s | %s | %s | %s | %s | %d / %d |\n",
			markdownCodeSpan(arm.Arm), arm.AcceptedGoals, arm.GoalsTotal, arm.AcceptedWithoutOwnerHelp,
			fmtOptFloat(arm.TokensPerAcceptedResult), fmtOptFloat(arm.UncachedPerAcceptedResult),
			fmtOptInt64(arm.AllStages.Total), fmtOptInt64(arm.OwnerManualMS), fmtOptInt64(arm.TotalAcceptanceMS),
			arm.RepeatFindings, arm.TotalReviewReturns)
	}

	b.WriteString("\n## Stage Token Split\n\n")
	b.WriteString("| Arm | Stage | Input Uncached | Output | Cache Read | Cache Write | Total | Complete |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | --- |\n")
	for _, arm := range []PilotArmSummary{report.Baseline, report.SelfCheck} {
		for _, stage := range []string{PilotAttemptACPRequest, PilotAttemptReviewRound, PilotAttemptManualFollowup} {
			st := arm.ByStage[stage]
			fmt.Fprintf(&b, "| %s | `%s` | %s | %s | %s | %s | %s | %t |\n",
				markdownCodeSpan(arm.Arm), stage, fmtOptInt64(st.InputUncached), fmtOptInt64(st.Output),
				fmtOptInt64(st.CacheRead), fmtOptInt64(st.CacheWrite), fmtOptInt64(st.Total), st.Complete)
		}
	}

	if len(report.CostComparison) > 0 {
		b.WriteString("\n## Cost Comparison (Separate From Tokens)\n\n")
		b.WriteString("| Currency | Baseline Total | Self-Check Total | Baseline / Accepted | Self-Check / Accepted | Savings Confirmed | Note |\n")
		b.WriteString("| --- | ---: | ---: | ---: | ---: | --- | --- |\n")
		for _, c := range report.CostComparison {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n",
				markdownCodeSpan(c.Currency), fmtOptFloat(c.BaselineTotal), fmtOptFloat(c.SelfCheckTotal),
				fmtOptFloat(c.BaselinePerAccepted), fmtOptFloat(c.SelfCheckPerAccepted),
				fmtOptBool(c.MonetarySavingsConfirmed), escapeMarkdownProse(c.CompletenessNote))
		}
	}

	b.WriteString("\n## Pairs\n\n")
	for _, p := range report.Pairs {
		fmt.Fprintf(&b, "- **Pair %d** (%s vs %s, %s, improved=%s): %s\n",
			p.PairID, markdownCodeSpan(p.BaselineGoalID), markdownCodeSpan(p.SelfCheckGoalID),
			markdownCodeSpan(p.ComparisonMode), fmtOptBool(p.SelfCheckImproved), escapeMarkdownProse(p.Detail))
	}
	writePilotMarkdownList(&b, "Stop Signals", report.StopSignals)
	writePilotMarkdownList(&b, "Protocol Violations", report.ProtocolViolations)
	writePilotMarkdownList(&b, "Completeness Gaps", report.CompletenessGaps)
	if len(report.AdvisorySizeSignals) > 0 {
		b.WriteString("\n## Advisory Size Signals\n\n")
		for _, s := range report.AdvisorySizeSignals {
			fmt.Fprintf(&b, "- Pair %d %s (%s): %s (%s, threshold %s; advisory only)\n",
				s.PairID, markdownCodeSpan(s.GoalID), markdownCodeSpan(s.Arm),
				markdownCodeSpan(s.Signal), escapeMarkdownProse(s.Observed), escapeMarkdownProse(s.Threshold))
		}
	}
	return b.String()
}

func writePilotArmText(b *strings.Builder, arm PilotArmSummary) {
	fmt.Fprintf(b, "\nArm %s: accepted=%d/%d (autonomous=%d owner_help=%d manual=%d rejected=%d) attempts=%d repeats=%d returns=%d\n",
		sanitizeInline(arm.Arm), arm.AcceptedGoals, arm.GoalsTotal, arm.AcceptedWithoutOwnerHelp, arm.AcceptedWithOwnerHelp,
		arm.AcceptedWithManualFollowup, arm.RejectedOrIncompleteGoals, arm.TotalAttempts, arm.RepeatFindings, arm.TotalReviewReturns)
	fmt.Fprintf(b, "  totals: uncached=%s output=%s cache_read=%s cache_write=%s total=%s complete=%t\n",
		fmtOptInt64(arm.AllStages.InputUncached), fmtOptInt64(arm.AllStages.Output),
		fmtOptInt64(arm.AllStages.CacheRead), fmtOptInt64(arm.AllStages.CacheWrite),
		fmtOptInt64(arm.AllStages.Total), arm.AllStages.Complete)
	for _, stage := range []string{PilotAttemptACPRequest, PilotAttemptReviewRound, PilotAttemptManualFollowup} {
		st := arm.ByStage[stage]
		fmt.Fprintf(b, "  stage %s: attempts=%d uncached=%s output=%s cache_read=%s cache_write=%s total=%s complete=%t\n",
			stage, st.Attempts, fmtOptInt64(st.InputUncached), fmtOptInt64(st.Output),
			fmtOptInt64(st.CacheRead), fmtOptInt64(st.CacheWrite), fmtOptInt64(st.Total), st.Complete)
	}
	fmt.Fprintf(b, "  per_accepted: tokens=%s uncached=%s | owner_manual_ms=%s total_acceptance_ms=%s\n",
		fmtOptFloat(arm.TokensPerAcceptedResult), fmtOptFloat(arm.UncachedPerAcceptedResult),
		fmtOptInt64(arm.OwnerManualMS), fmtOptInt64(arm.TotalAcceptanceMS))
}

func writePilotListSection(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "\n%s:\n", title)
	for _, it := range items {
		fmt.Fprintf(b, "  - %s\n", sanitizeInline(it))
	}
}

func writePilotMarkdownList(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	fmt.Fprintf(b, "\n## %s\n\n", title)
	for _, it := range items {
		fmt.Fprintf(b, "- %s\n", escapeMarkdownProse(it))
	}
}

func fmtOptInt64(v *int64) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%d", *v)
}

func fmtOptFloat(v *float64) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.2f", *v)
}

func fmtOptBool(v *bool) string {
	if v == nil {
		return "unknown"
	}
	if *v {
		return "true"
	}
	return "false"
}
