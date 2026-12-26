package efficiency

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// PilotRequestReviewStatsArtifact captures the verifiable subset of a saved
// `artelctl stats reviews --request UUID --json` snapshot.
type PilotRequestReviewStatsArtifact struct {
	ProjectID string        `json:"project_id"`
	RequestID string        `json:"request_id"`
	Window    MetricsWindow `json:"window"`
	ACP       struct {
		Totals struct {
			Usage UsageMetrics `json:"usage"`
		} `json:"totals"`
	} `json:"acp"`
	Rounds []struct {
		Round  int    `json:"round"`
		Task   string `json:"revmux_task"`
		Run    string `json:"revmux_run"`
		Revmux struct {
			Tokens struct {
				Total *int64 `json:"total"`
			} `json:"tokens"`
		} `json:"revmux"`
	} `json:"rounds"`
}

// LoadPilotManifest reads and strictly validates a token-utility pilot manifest
// and any linked local source artifacts without network, daemon, or Git access.
func LoadPilotManifest(path string) (*LoadedPilot, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(path))
	if cleanPath == "" || cleanPath == "." {
		return nil, errors.New("manifest path must be non-empty")
	}
	data, err := readBoundedNoFollowFile(cleanPath)
	if err != nil {
		return nil, err
	}
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return nil, fmt.Errorf("%s: %w", cleanPath, err)
	}
	manifest, err := decodeStrictJSON[PilotManifest](data)
	if err != nil {
		return nil, fmt.Errorf("%s: decode manifest: %w", cleanPath, err)
	}
	if err := validatePilotManifestStructure(&manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", cleanPath, err)
	}

	baseDir := filepath.Dir(cleanPath)
	artifacts := make(map[string]PilotArtifactRef)
	flowHistories := make(map[string]PilotFlowHistoryArtifact)
	inputPaths := []string{cleanPath}

	for _, pair := range manifest.Pairs {
		for _, goal := range pair.Goals {
			if strings.TrimSpace(goal.FlowHistoryFile) != "" {
				fh, fullPath, err := loadPilotFlowHistory(baseDir, goal.FlowHistoryFile)
				if err != nil {
					return nil, fmt.Errorf("goal %s: %w", goal.GoalID, err)
				}
				flowHistories[goal.GoalID] = fh
				inputPaths = append(inputPaths, fullPath)
			}
			for _, att := range goal.Attempts {
				if strings.TrimSpace(att.SourceFile) == "" {
					continue
				}
				ref, err := loadPilotSourceArtifact(baseDir, att)
				if err != nil {
					return nil, fmt.Errorf("goal %s attempt %s: %w", goal.GoalID, att.AttemptID, err)
				}
				artifacts[att.AttemptID] = ref
				inputPaths = append(inputPaths, ref.FullPath)
			}
		}
	}

	return &LoadedPilot{
		ManifestPath: cleanPath,
		Manifest:     manifest,
		Artifacts:    artifacts,
		FlowHistory:  flowHistories,
		InputPaths:   inputPaths,
	}, nil
}

func readBoundedNoFollowFile(path string) ([]byte, error) {
	clean := filepath.Clean(path)
	linfo, err := os.Lstat(clean)
	if err != nil {
		return nil, fmt.Errorf("lstat %s: %w", clean, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: symlinks are not permitted", clean)
	}
	if !linfo.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: expected regular file", clean)
	}
	if linfo.Size() > maxInputBytes {
		return nil, fmt.Errorf("%s: file exceeds %d byte limit", clean, maxInputBytes)
	}
	// #nosec G304 -- Offline pilot analyzer intentionally reads local manifest/artifact files with O_NOFOLLOW|O_NONBLOCK.
	f, err := os.OpenFile(clean, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", clean, err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", clean, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(linfo, opened) {
		return nil, fmt.Errorf("%s: file changed or not regular", clean)
	}
	return readBoundedReader(f, clean)
}

func resolveContainedRelFile(baseDir, rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return "", errors.New("relative artifact path must be non-empty")
	}
	if filepath.IsAbs(trimmed) {
		return "", fmt.Errorf("artifact path %q must be relative to manifest directory", rel)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact path %q escapes manifest directory", rel)
	}
	cur := filepath.Clean(baseDir)
	parts := strings.Split(cleaned, string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("artifact path %q has unsafe path segment", rel)
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", fmt.Errorf("artifact path %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("artifact path %q: symlink component not permitted", rel)
		}
	}
	return cur, nil
}

func loadPilotFlowHistory(baseDir, rel string) (PilotFlowHistoryArtifact, string, error) {
	fullPath, err := resolveContainedRelFile(baseDir, rel)
	if err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file: %w", err)
	}
	data, err := readBoundedNoFollowFile(fullPath)
	if err != nil {
		return PilotFlowHistoryArtifact{}, "", err
	}
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
	}
	var fh PilotFlowHistoryArtifact
	if err := json.Unmarshal(data, &fh); err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: invalid JSON: %w", rel, err)
	}
	if strings.TrimSpace(fh.Unit.ID) == "" {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: missing unit.id", rel)
	}
	return fh, fullPath, nil
}

func loadPilotSourceArtifact(baseDir string, att PilotAttempt) (PilotArtifactRef, error) {
	fullPath, err := resolveContainedRelFile(baseDir, att.SourceFile)
	if err != nil {
		return PilotArtifactRef{}, err
	}
	data, err := readBoundedNoFollowFile(fullPath)
	if err != nil {
		return PilotArtifactRef{}, err
	}
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return PilotArtifactRef{}, fmt.Errorf("source_file %q: %w", att.SourceFile, err)
	}
	ref := PilotArtifactRef{
		AttemptID: att.AttemptID,
		RelPath:   filepath.Clean(att.SourceFile),
		FullPath:  fullPath,
		Kind:      att.Kind,
	}
	switch att.Kind {
	case PilotAttemptACPRequest:
		if err := parsePilotACPArtifact(data, &ref); err != nil {
			return PilotArtifactRef{}, fmt.Errorf("source_file %q: %w", att.SourceFile, err)
		}
	case PilotAttemptReviewRound:
		var rev PilotRevmuxArtifact
		if err := json.Unmarshal(data, &rev); err != nil {
			return PilotArtifactRef{}, fmt.Errorf("source_file %q: invalid revmux JSON: %w", att.SourceFile, err)
		}
		if strings.TrimSpace(rev.Scope.Task) == "" || strings.TrimSpace(rev.Scope.Run) == "" {
			return PilotArtifactRef{}, fmt.Errorf("source_file %q: revmux artifact missing scope.task or scope.run", att.SourceFile)
		}
		ref.RevmuxReport = &rev
	default:
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(data, &obj); err != nil {
			return PilotArtifactRef{}, fmt.Errorf("source_file %q: expected JSON object: %w", att.SourceFile, err)
		}
	}
	return ref, nil
}

func parsePilotACPArtifact(data []byte, ref *PilotArtifactRef) error {
	_, keys, err := parseJSONObjectKeys(ref.RelPath, data)
	if err != nil {
		return err
	}
	// Reject card-level (`stats task`) snapshots masquerading as request-level reports.
	if _, hasCardID := keys["card_id"]; hasCardID {
		return errors.New("expected request-level stats snapshot, got card/task report (card_id present)")
	}
	if _, hasACP := keys["acp"]; hasACP {
		var revStats PilotRequestReviewStatsArtifact
		if err := json.Unmarshal(data, &revStats); err != nil {
			return fmt.Errorf("invalid stats reviews JSON: %w", err)
		}
		if strings.TrimSpace(revStats.RequestID) == "" {
			return errors.New("stats reviews artifact missing request_id")
		}
		ref.ReviewStats = &revStats
		return nil
	}
	var req ReportRequestWrapper
	if err := json.Unmarshal(data, &req.Report); err != nil {
		return fmt.Errorf("invalid stats request JSON: %w", err)
	}
	if strings.TrimSpace(req.Report.RequestID) == "" {
		return errors.New("stats request artifact missing request_id")
	}
	ref.RequestReport = &req.Report
	return nil
}

// ReportRequestWrapper isolates RequestMetricsReport decoding while retaining
// RequestMetricsReport.UnmarshalJSON strictness.
type ReportRequestWrapper struct {
	Report RequestMetricsReport
}

func rejectDuplicateJSONKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := checkJSONValueNoDupKeys(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

func checkJSONValueNoDupKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("expected JSON object key")
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			seen[key] = struct{}{}
			if err := checkJSONValueNoDupKeys(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	case '[':
		for dec.More() {
			if err := checkJSONValueNoDupKeys(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token()
		return err
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

func validatePilotManifestStructure(m *PilotManifest) error {
	if m.SchemaVersion != PilotSchemaVersion {
		return fmt.Errorf("unsupported schema_version %q (expected %q)", m.SchemaVersion, PilotSchemaVersion)
	}
	if strings.TrimSpace(m.PilotID) == "" {
		return errors.New("pilot_id is required")
	}
	if strings.TrimSpace(m.Title) == "" {
		return errors.New("title is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(m.CreatedAt)); err != nil {
		return fmt.Errorf("invalid created_at %q (expected RFC3339): %w", m.CreatedAt, err)
	}
	if err := validatePilotInvariants(m.Invariants); err != nil {
		return err
	}
	if len(m.Pairs) == 0 {
		return errors.New("pairs must be non-empty")
	}
	return validatePilotPairs(m.Pairs)
}

func validatePilotInvariants(inv PilotInvariants) error {
	if strings.TrimSpace(inv.Project) == "" {
		return errors.New("invariants.project is required")
	}
	if strings.TrimSpace(inv.CoordinatorProfile) == "" || strings.TrimSpace(inv.DeveloperProfile) == "" {
		return errors.New("invariants.coordinator_profile and developer_profile are required")
	}
	if strings.TrimSpace(inv.ReviewProfile) == "" || strings.TrimSpace(inv.ChecksProfile) == "" {
		return errors.New("invariants.review_profile and checks_profile are required")
	}
	if strings.TrimSpace(inv.CheckOrderMode) == "" || strings.TrimSpace(inv.PermissionsBoundary) == "" {
		return errors.New("invariants.check_order_mode and permissions_boundary are required")
	}
	if inv.MaxReviewRounds < 1 {
		return errors.New("invariants.max_review_rounds must be >= 1")
	}
	return nil
}

type pilotUniquenessSet struct {
	pairIDs       map[int]struct{}
	goalIDs       map[string]struct{}
	attemptIDs    map[string]struct{}
	acpRequestIDs map[string]string
	reviewRuns    map[string]string
}

func validatePilotPairs(pairs []PilotPair) error {
	uniq := pilotUniquenessSet{
		pairIDs:       make(map[int]struct{}),
		goalIDs:       make(map[string]struct{}),
		attemptIDs:    make(map[string]struct{}),
		acpRequestIDs: make(map[string]string),
		reviewRuns:    make(map[string]string),
	}
	for _, pair := range pairs {
		if pair.PairID < 1 {
			return fmt.Errorf("pair_id must be >= 1, got %d", pair.PairID)
		}
		if _, dup := uniq.pairIDs[pair.PairID]; dup {
			return fmt.Errorf("duplicate pair_id %d", pair.PairID)
		}
		uniq.pairIDs[pair.PairID] = struct{}{}
		if strings.TrimSpace(pair.ComparabilityNote) == "" {
			return fmt.Errorf("pair %d: comparability_note is required", pair.PairID)
		}
		if len(pair.Goals) != 2 {
			return fmt.Errorf("pair %d: expected exactly 2 goals (baseline and self_check), got %d", pair.PairID, len(pair.Goals))
		}
		seenArms := make(map[string]struct{}, 2)
		for _, goal := range pair.Goals {
			if err := validatePilotGoal(pair.PairID, goal, seenArms, &uniq); err != nil {
				return err
			}
		}
		if _, hasBase := seenArms[PilotArmBaseline]; !hasBase {
			return fmt.Errorf("pair %d: missing baseline goal", pair.PairID)
		}
		if _, hasSC := seenArms[PilotArmSelfCheck]; !hasSC {
			return fmt.Errorf("pair %d: missing self_check goal", pair.PairID)
		}
	}
	return nil
}

func validatePilotGoal(pairID int, goal PilotGoal, seenArms map[string]struct{}, uniq *pilotUniquenessSet) error {
	if strings.TrimSpace(goal.GoalID) == "" {
		return fmt.Errorf("pair %d: goal_id is required", pairID)
	}
	if _, dup := uniq.goalIDs[goal.GoalID]; dup {
		return fmt.Errorf("duplicate goal_id %q", goal.GoalID)
	}
	uniq.goalIDs[goal.GoalID] = struct{}{}
	if goal.Arm != PilotArmBaseline && goal.Arm != PilotArmSelfCheck {
		return fmt.Errorf("goal %s: invalid arm %q", goal.GoalID, goal.Arm)
	}
	if _, dup := seenArms[goal.Arm]; dup {
		return fmt.Errorf("pair %d: duplicate arm %q", pairID, goal.Arm)
	}
	seenArms[goal.Arm] = struct{}{}
	if strings.TrimSpace(goal.AcceptanceBound) == "" {
		return fmt.Errorf("goal %s: acceptance_boundary is required", goal.GoalID)
	}
	if !isValidPilotOutcome(goal.Outcome) {
		return fmt.Errorf("goal %s: invalid outcome %q", goal.GoalID, goal.Outcome)
	}
	if err := validatePilotGoalNumericFields(goal); err != nil {
		return err
	}
	if len(goal.Attempts) == 0 {
		return fmt.Errorf("goal %s: attempts must be non-empty", goal.GoalID)
	}
	reviewAttemptIDs := make(map[string]struct{})
	for _, att := range goal.Attempts {
		if err := validatePilotAttempt(goal.GoalID, att, uniq); err != nil {
			return err
		}
		if att.Kind == PilotAttemptReviewRound {
			reviewAttemptIDs[att.AttemptID] = struct{}{}
		}
	}
	seenReturnKeys := make(map[string]struct{}, len(goal.ReviewReturns))
	for _, ret := range goal.ReviewReturns {
		if err := validatePilotReviewReturn(goal.GoalID, ret, reviewAttemptIDs, seenReturnKeys); err != nil {
			return err
		}
	}
	return nil
}

func validatePilotGoalNumericFields(goal PilotGoal) error {
	if goal.OwnerManualMS != nil && *goal.OwnerManualMS < 0 {
		return fmt.Errorf("goal %s: owner_manual_ms must be >= 0", goal.GoalID)
	}
	if goal.TotalAcceptanceMS != nil && *goal.TotalAcceptanceMS < 0 {
		return fmt.Errorf("goal %s: total_acceptance_ms must be >= 0", goal.GoalID)
	}
	if goal.RoundsToAccept != nil && *goal.RoundsToAccept < 1 {
		return fmt.Errorf("goal %s: rounds_to_accept must be >= 1", goal.GoalID)
	}
	if goal.PostAcceptance7d.MissedMajorOrCritical != nil && *goal.PostAcceptance7d.MissedMajorOrCritical < 0 {
		return fmt.Errorf("goal %s: missed_major_or_critical must be >= 0", goal.GoalID)
	}
	return nil
}

func validatePilotAttempt(goalID string, att PilotAttempt, uniq *pilotUniquenessSet) error {
	if strings.TrimSpace(att.AttemptID) == "" {
		return fmt.Errorf("goal %s: attempt_id is required", goalID)
	}
	if _, dup := uniq.attemptIDs[att.AttemptID]; dup {
		return fmt.Errorf("duplicate attempt_id %q", att.AttemptID)
	}
	uniq.attemptIDs[att.AttemptID] = struct{}{}
	if !isValidPilotAttemptKind(att.Kind) {
		return fmt.Errorf("goal %s attempt %s: invalid kind %q", goalID, att.AttemptID, att.Kind)
	}
	if !isValidPilotAttemptStatus(att.Status) {
		return fmt.Errorf("goal %s attempt %s: invalid status %q", goalID, att.AttemptID, att.Status)
	}
	if err := validatePilotAttemptIdentity(goalID, att, uniq); err != nil {
		return err
	}
	if att.Turns != nil && *att.Turns < 0 {
		return fmt.Errorf("goal %s attempt %s: turns must be >= 0", goalID, att.AttemptID)
	}
	if att.DurationMS != nil && *att.DurationMS < 0 {
		return fmt.Errorf("goal %s attempt %s: duration_ms must be >= 0", goalID, att.AttemptID)
	}
	return validatePilotStageUsage(goalID, att.AttemptID, att.Usage)
}

func validatePilotAttemptIdentity(goalID string, att PilotAttempt, uniq *pilotUniquenessSet) error {
	if att.Kind == PilotAttemptACPRequest {
		reqID := strings.TrimSpace(att.RequestID)
		if reqID == "" {
			return fmt.Errorf("goal %s attempt %s: acp_request requires request_id", goalID, att.AttemptID)
		}
		if prev, dup := uniq.acpRequestIDs[reqID]; dup {
			return fmt.Errorf("duplicate acp_request request_id %q (attempts %s and %s)", reqID, prev, att.AttemptID)
		}
		uniq.acpRequestIDs[reqID] = att.AttemptID
	}
	if att.Kind == PilotAttemptReviewRound {
		task := strings.TrimSpace(att.ReviewTask)
		run := strings.TrimSpace(att.ReviewRun)
		if task == "" || run == "" {
			return fmt.Errorf("goal %s attempt %s: review_round requires review_task and review_run", goalID, att.AttemptID)
		}
		key := task + "\x00" + run
		if prev, dup := uniq.reviewRuns[key]; dup {
			return fmt.Errorf("duplicate review_round (%s, %s) across attempts %s and %s", task, run, prev, att.AttemptID)
		}
		uniq.reviewRuns[key] = att.AttemptID
	}
	return nil
}

func validatePilotStageUsage(goalID, attemptID string, u PilotStageUsage) error {
	switch u.TokenAccountingBasis {
	case PilotAccountingUncachedSplitVerified, PilotAccountingAggregateOnly, PilotAccountingUnknown:
	default:
		return fmt.Errorf("goal %s attempt %s: invalid token_accounting_basis %q", goalID, attemptID, u.TokenAccountingBasis)
	}
	for name, ptr := range map[string]*int64{
		"input_uncached": u.InputUncached,
		"output":         u.Output,
		"cache_read":     u.CacheRead,
		"cache_write":    u.CacheWrite,
		"thought":        u.Thought,
		"total":          u.Total,
	} {
		if ptr != nil && *ptr < 0 {
			return fmt.Errorf("goal %s attempt %s: usage.%s must be >= 0", goalID, attemptID, name)
		}
	}
	if u.ReportedTurns < 0 || u.MissingTurns < 0 || u.TotalTurns < 0 {
		return fmt.Errorf("goal %s attempt %s: turn counts must be >= 0", goalID, attemptID)
	}
	if u.ReportedTurns+u.MissingTurns != u.TotalTurns {
		return fmt.Errorf("goal %s attempt %s: reported_turns (%d) + missing_turns (%d) != total_turns (%d)",
			goalID, attemptID, u.ReportedTurns, u.MissingTurns, u.TotalTurns)
	}
	return validatePilotCostRecords(goalID, attemptID, u.CostByCurrency)
}

func validatePilotCostRecords(goalID, attemptID string, costs []PilotCostRecord) error {
	seenCur := make(map[string]struct{}, len(costs))
	for _, c := range costs {
		cur := strings.TrimSpace(c.Currency)
		if cur == "" {
			return fmt.Errorf("goal %s attempt %s: cost currency must be non-empty", goalID, attemptID)
		}
		if _, dup := seenCur[cur]; dup {
			return fmt.Errorf("goal %s attempt %s: duplicate cost currency %q", goalID, attemptID, cur)
		}
		seenCur[cur] = struct{}{}
		if c.Amount != nil && *c.Amount < 0 {
			return fmt.Errorf("goal %s attempt %s: cost amount for %s must be >= 0", goalID, attemptID, cur)
		}
		if c.ReportedTurns < 0 || c.MissingTurns < 0 || c.TotalTurns < 0 || c.ReportedTurns+c.MissingTurns != c.TotalTurns {
			return fmt.Errorf("goal %s attempt %s: inconsistent cost turn counts for %s", goalID, attemptID, cur)
		}
	}
	return nil
}

func validatePilotReviewReturn(goalID string, ret PilotReviewReturn, reviewAttemptIDs, seenKeys map[string]struct{}) error {
	if ret.Round < 1 {
		return fmt.Errorf("goal %s: review return round must be >= 1", goalID)
	}
	attID := strings.TrimSpace(ret.AttemptID)
	if attID == "" {
		return fmt.Errorf("goal %s finding %s: attempt_id referencing a review_round attempt is required", goalID, ret.FindingID)
	}
	if _, ok := reviewAttemptIDs[attID]; !ok {
		return fmt.Errorf("goal %s finding %s: attempt_id %q does not match any review_round attempt on this goal", goalID, ret.FindingID, attID)
	}
	if strings.TrimSpace(ret.FindingID) == "" || strings.TrimSpace(ret.RuleID) == "" {
		return fmt.Errorf("goal %s: review return requires finding_id and rule_id", goalID)
	}
	dedupKey := attID + "\x00" + strings.TrimSpace(ret.FindingID)
	if _, dup := seenKeys[dedupKey]; dup {
		return fmt.Errorf("goal %s: duplicate review return finding_id %q on attempt %q", goalID, ret.FindingID, attID)
	}
	seenKeys[dedupKey] = struct{}{}
	if strings.TrimSpace(ret.Condition) == "" || strings.TrimSpace(ret.ObservedFailure) == "" || strings.TrimSpace(ret.Reproduction) == "" {
		return fmt.Errorf("goal %s finding %s: condition, observed_failure, and reproduction are required", goalID, ret.FindingID)
	}
	switch ret.Classification {
	case PilotReturnRepeat, PilotReturnSameRuleOtherCase, PilotReturnNewDefect:
		return nil
	default:
		return fmt.Errorf("goal %s finding %s: invalid classification %q", goalID, ret.FindingID, ret.Classification)
	}
}

func isValidPilotOutcome(outcome string) bool {
	switch outcome {
	case PilotOutcomeAcceptedAutonomous, PilotOutcomeAcceptedOwnerHelp,
		PilotOutcomeAcceptedManualFollowup, PilotOutcomeRejectedOrIncomplete:
		return true
	default:
		return false
	}
}

func isPilotOutcomeAccepted(outcome string) bool {
	return outcome == PilotOutcomeAcceptedAutonomous ||
		outcome == PilotOutcomeAcceptedOwnerHelp ||
		outcome == PilotOutcomeAcceptedManualFollowup
}

func isValidPilotAttemptKind(kind string) bool {
	return kind == PilotAttemptACPRequest || kind == PilotAttemptReviewRound || kind == PilotAttemptManualFollowup
}

func isValidPilotAttemptStatus(status string) bool {
	switch status {
	case PilotAttemptStatusPassed, PilotAttemptStatusFailed, PilotAttemptStatusBlocked,
		PilotAttemptStatusCancelled, PilotAttemptStatusCompleted:
		return true
	default:
		return false
	}
}
