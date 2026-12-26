package efficiency

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
	"unicode"

	"golang.org/x/sys/unix"
)

// LoadPilotManifest reads and strictly validates a token-utility pilot manifest
// and any linked local source artifacts without network, daemon, or Git access.
func LoadPilotManifest(path string) (*LoadedPilot, error) {
	cleanPath := filepath.Clean(strings.TrimSpace(path))
	if cleanPath == "" || cleanPath == "." {
		return nil, errors.New("manifest path must be non-empty")
	}
	data, manifestInfo, err := readBoundedNoFollowFile(cleanPath)
	if err != nil {
		return nil, err
	}
	if err := rejectDuplicateAndNonCanonicalKeys(data, reflect.TypeOf(PilotManifest{})); err != nil {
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
	root, err := os.OpenRoot(baseDir)
	if err != nil {
		return nil, fmt.Errorf("%s: open manifest directory: %w", cleanPath, err)
	}
	defer func() { _ = root.Close() }()

	artifacts := make(map[string]PilotArtifactRef)
	flowHistories := make(map[string]PilotFlowHistoryArtifact)
	inputPaths := []string{cleanPath}
	var seenAttemptArtifactInfos []os.FileInfo

	for _, pair := range manifest.Pairs {
		for _, goal := range pair.Goals {
			if strings.TrimSpace(goal.FlowHistoryFile) != "" {
				fh, fullPath, err := loadPilotFlowHistory(root, baseDir, manifestInfo, goal.FlowHistoryFile)
				if err != nil {
					return nil, fmt.Errorf("goal %q: %w", goal.GoalID, err)
				}
				flowHistories[goal.GoalID] = fh
				inputPaths = append(inputPaths, fullPath)
			}
			for _, att := range goal.Attempts {
				if strings.TrimSpace(att.SourceFile) == "" {
					continue
				}
				ref, artInfo, err := loadPilotSourceArtifact(root, baseDir, manifestInfo, att)
				if err != nil {
					return nil, fmt.Errorf("goal %q attempt %q: %w", goal.GoalID, att.AttemptID, err)
				}
				for _, prev := range seenAttemptArtifactInfos {
					if os.SameFile(prev, artInfo) {
						return nil, fmt.Errorf("goal %q attempt %q: source_file %q reuses an artifact already bound to another attempt", goal.GoalID, att.AttemptID, att.SourceFile)
					}
				}
				seenAttemptArtifactInfos = append(seenAttemptArtifactInfos, artInfo)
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

func readBoundedNoFollowFile(path string) ([]byte, os.FileInfo, error) {
	clean := filepath.Clean(path)
	linfo, err := os.Lstat(clean)
	if err != nil {
		return nil, nil, fmt.Errorf("lstat %s: %w", clean, err)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%s: symlinks are not permitted", clean)
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s: expected regular file", clean)
	}
	if linfo.Size() > maxInputBytes {
		return nil, nil, fmt.Errorf("%s: file exceeds %d byte limit", clean, maxInputBytes)
	}
	// #nosec G304 -- Offline pilot analyzer intentionally reads local manifest files with O_NOFOLLOW|O_NONBLOCK.
	f, err := os.OpenFile(clean, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", clean, err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, nil, fmt.Errorf("stat %s: %w", clean, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(linfo, opened) {
		return nil, nil, fmt.Errorf("%s: file changed or not regular", clean)
	}
	data, err := readBoundedReader(f, clean)
	return data, opened, err
}

func statRootedRegularLeaf(root *os.Root, rel, cleaned string) (os.FileInfo, error) {
	segs := strings.Split(cleaned, string(filepath.Separator))
	cur := ""
	var leafInfo os.FileInfo
	for i, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("artifact path %q has unsafe path segment", rel)
		}
		if cur == "" {
			cur = seg
		} else {
			cur = filepath.Join(cur, seg)
		}
		info, err := root.Lstat(cur)
		if err != nil {
			return nil, fmt.Errorf("artifact path %q: %w", rel, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("artifact path %q: symlink component not permitted", rel)
		}
		if i == len(segs)-1 {
			if !info.Mode().IsRegular() {
				return nil, fmt.Errorf("artifact %q: expected regular file", rel)
			}
			if info.Size() > maxInputBytes {
				return nil, fmt.Errorf("artifact %q: exceeds %d byte limit", rel, maxInputBytes)
			}
			leafInfo = info
		} else if !info.IsDir() {
			return nil, fmt.Errorf("artifact path %q: intermediate component is not a directory", rel)
		}
	}
	return leafInfo, nil
}

func readRootedArtifactFile(root *os.Root, baseDir string, manifestInfo os.FileInfo, rel string) ([]byte, string, os.FileInfo, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return nil, "", nil, errors.New("artifact path must be non-empty")
	}
	if filepath.IsAbs(trimmed) {
		return nil, "", nil, fmt.Errorf("artifact path %q must be relative to manifest directory", rel)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return nil, "", nil, fmt.Errorf("artifact path %q escapes manifest directory", rel)
	}
	leafInfo, err := statRootedRegularLeaf(root, rel, cleaned)
	if err != nil {
		return nil, "", nil, err
	}
	f, err := root.OpenFile(cleaned, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", nil, fmt.Errorf("open artifact %q: %w", rel, err)
	}
	defer func() { _ = f.Close() }()
	opened, err := f.Stat()
	if err != nil {
		return nil, "", nil, fmt.Errorf("stat artifact %q: %w", rel, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(leafInfo, opened) {
		return nil, "", nil, fmt.Errorf("artifact %q: file changed or not regular", rel)
	}
	if opened.Size() > maxInputBytes {
		return nil, "", nil, fmt.Errorf("artifact %q: exceeds %d byte limit", rel, maxInputBytes)
	}
	if os.SameFile(manifestInfo, opened) {
		return nil, "", nil, fmt.Errorf("artifact %q must not alias the manifest file", rel)
	}
	data, err := readBoundedReader(f, rel)
	if err != nil {
		return nil, "", nil, err
	}
	return data, filepath.Join(baseDir, cleaned), opened, nil
}

func loadPilotFlowHistory(root *os.Root, baseDir string, manifestInfo os.FileInfo, rel string) (PilotFlowHistoryArtifact, string, error) {
	data, fullPath, _, err := readRootedArtifactFile(root, baseDir, manifestInfo, rel)
	if err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file: %w", err)
	}
	if err := rejectDuplicateAndNonCanonicalKeys(data, nil); err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
	}
	_, keys, err := parseJSONObjectKeys(rel, data)
	if err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
	}
	if err := requireCanonicalArtifactKeys(keys, "project_id", "window", "unit"); err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
	}
	if winObj := jsonObject(keys, "window"); winObj != nil {
		if err := requireCanonicalArtifactKeys(winObj, "as_of", "from", "to"); err != nil {
			return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
		}
	}
	if unitObj := jsonObject(keys, "unit"); unitObj != nil {
		if err := requireCanonicalArtifactKeys(unitObj, "item", "attempts"); err != nil {
			return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
		}
		if itemObj := jsonObject(unitObj, "item"); itemObj != nil {
			if err := requireCanonicalArtifactKeys(itemObj, "unit_id", "state", "boundary", "attempts_count", "external_assisted"); err != nil {
				return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: %w", rel, err)
			}
		}
	}
	var fh PilotFlowHistoryArtifact
	if err := json.Unmarshal(data, &fh); err != nil {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: invalid JSON: %w", rel, err)
	}
	if fh.Unit == nil || strings.TrimSpace(fh.Unit.Item.UnitID) == "" {
		return PilotFlowHistoryArtifact{}, "", fmt.Errorf("flow_history_file %q: missing unit.item.unit_id", rel)
	}
	return fh, fullPath, nil
}

func loadPilotSourceArtifact(root *os.Root, baseDir string, manifestInfo os.FileInfo, att PilotAttempt) (PilotArtifactRef, os.FileInfo, error) {
	data, fullPath, artInfo, err := readRootedArtifactFile(root, baseDir, manifestInfo, att.SourceFile)
	if err != nil {
		return PilotArtifactRef{}, nil, err
	}
	if err := rejectDuplicateAndNonCanonicalKeys(data, nil); err != nil {
		return PilotArtifactRef{}, nil, fmt.Errorf("source_file %q: %w", att.SourceFile, err)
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
			return PilotArtifactRef{}, nil, fmt.Errorf("source_file %q: %w", att.SourceFile, err)
		}
	case PilotAttemptReviewRound:
		if err := parsePilotRevmuxArtifact(data, &ref); err != nil {
			return PilotArtifactRef{}, nil, fmt.Errorf("source_file %q: %w", att.SourceFile, err)
		}
	default:
		if err := parsePilotManualArtifact(data, ref.RelPath); err != nil {
			return PilotArtifactRef{}, nil, fmt.Errorf("source_file %q: %w", att.SourceFile, err)
		}
	}
	return ref, artInfo, nil
}

func parsePilotACPArtifact(data []byte, ref *PilotArtifactRef) error {
	_, keys, err := parseJSONObjectKeys(ref.RelPath, data)
	if err != nil {
		return err
	}
	if err := requireCanonicalArtifactKeys(keys, "card_id", "project_id", "request_id", "request_state", "flow", "effort", "autonomy", "external_completion", "window", "usage", "acp", "revmux", "rounds", "agents"); err != nil {
		return err
	}
	if flowObj := jsonObject(keys, "flow"); flowObj != nil {
		if err := requireCanonicalArtifactKeys(flowObj, "state"); err != nil {
			return err
		}
	}
	if _, hasCardID := keys["card_id"]; hasCardID {
		return errors.New("expected request-level stats snapshot, got card/task report (card_id present)")
	}
	ref.HasWindow = jsonFieldPresent(keys, "window")
	if _, hasACP := keys["acp"]; hasACP {
		acpObj := jsonObject(keys, "acp")
		if err := requireCanonicalArtifactKeys(acpObj, "totals"); err != nil {
			return err
		}
		totalsObj := jsonObject(acpObj, "totals")
		if err := requireCanonicalArtifactKeys(totalsObj, "effort", "usage"); err != nil {
			return err
		}
		if revObj := jsonObject(keys, "revmux"); revObj != nil {
			if err := requireCanonicalArtifactKeys(revObj, "total_rounds", "active_rounds"); err != nil {
				return err
			}
		}
		ref.HasUsage = jsonFieldPresent(totalsObj, "usage")
		var revStats PilotRequestReviewStatsArtifact
		if err := json.Unmarshal(data, &revStats); err != nil {
			return fmt.Errorf("invalid stats reviews JSON: %w", err)
		}
		if strings.TrimSpace(revStats.RequestID) == "" {
			return errors.New("stats reviews artifact missing request_id")
		}
		revStats.HasRounds = jsonFieldPresent(keys, "rounds")
		ref.ReviewStats = &revStats
		return nil
	}
	ref.HasUsage = jsonFieldPresent(keys, "usage")
	var req ReportRequestMetrics
	if err := json.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("invalid stats request JSON: %w", err)
	}
	if strings.TrimSpace(req.RequestID) == "" {
		return errors.New("stats request artifact missing request_id")
	}
	copyReq := RequestMetricsReport(req)
	ref.RequestReport = &copyReq
	return nil
}

// ReportRequestMetrics aliases RequestMetricsReport for direct strict unmarshalling.
type ReportRequestMetrics = RequestMetricsReport

func parsePilotRevmuxArtifact(data []byte, ref *PilotArtifactRef) error {
	_, keys, err := parseJSONObjectKeys(ref.RelPath, data)
	if err != nil {
		return err
	}
	if err := requireCanonicalArtifactKeys(keys, "scope", "sources", "gate_passed", "gating_count", "findings", "stats"); err != nil {
		return err
	}
	if srcObj := jsonObject(keys, "sources"); srcObj != nil {
		if err := requireCanonicalArtifactKeys(srcObj, "expected", "reported", "degraded", "agents"); err != nil {
			return err
		}
	}
	if statsObj := jsonObject(keys, "stats"); statsObj != nil {
		if err := requireCanonicalArtifactKeys(statsObj, "duration_ms", "tokens", "stages"); err != nil {
			return err
		}
	}
	var rev PilotRevmuxArtifact
	if err := json.Unmarshal(data, &rev); err != nil {
		return fmt.Errorf("invalid revmux JSON: %w", err)
	}
	if strings.TrimSpace(rev.Scope.Task) == "" || strings.TrimSpace(rev.Scope.Run) == "" {
		return errors.New("revmux artifact missing scope.task or scope.run")
	}
	rev.HasFindings = jsonFieldPresent(keys, "findings")
	if srcObj := jsonObject(keys, "sources"); srcObj != nil {
		_, rev.HasDegraded = srcObj["degraded"]
		_, rev.HasAgents = srcObj["agents"]
	}
	ref.RevmuxReport = &rev
	return nil
}

func parsePilotManualArtifact(data []byte, relPath string) error {
	_, keys, err := parseJSONObjectKeys(relPath, data)
	if err != nil {
		return err
	}
	if err := requireCanonicalArtifactKeys(keys, "request_id", "scope", "gate_passed"); err != nil {
		return err
	}
	if _, hasReq := keys["request_id"]; hasReq {
		return errors.New("manual_followup source_file must not be an ACP request report (request_id present)")
	}
	if _, hasScope := keys["scope"]; hasScope {
		if _, hasGate := keys["gate_passed"]; hasGate {
			return errors.New("manual_followup source_file must not be a revmux report")
		}
	}
	return nil
}

// requireCanonicalArtifactKeys rejects non-canonical case-folded spellings of known
// structural JSON keys so json.Unmarshal cannot populate fields missed by presence checks.
func requireCanonicalArtifactKeys(keys map[string]json.RawMessage, canonical ...string) error {
	if len(keys) == 0 {
		return nil
	}
	for k := range keys {
		for _, want := range canonical {
			if k != want && strings.EqualFold(k, want) {
				return fmt.Errorf("non-canonical JSON key %q (expected %q)", k, want)
			}
		}
	}
	return nil
}

// simpleFoldCanonical maps each rune to the minimum rune in its Unicode simple
// case-folding equivalence class, matching encoding/json's strings.EqualFold matching.
func simpleFoldCanonical(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		minR := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < minR {
				minR = next
			}
		}
		b.WriteRune(minR)
	}
	return b.String()
}

// rejectDuplicateAndNonCanonicalKeys verifies that every JSON object has no
// Unicode-fold-aliased duplicate keys and, when rootType is non-nil, that every
// key matches the exact case-sensitive json tag on the target struct.
func rejectDuplicateAndNonCanonicalKeys(data []byte, rootType reflect.Type) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := checkTypedJSONValue(dec, rootType); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

func checkTypedJSONValue(dec *json.Decoder, typ reflect.Type) error {
	for typ != nil && typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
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
		return checkTypedJSONObject(dec, typ)
	case '[':
		return checkTypedJSONArray(dec, typ)
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

func checkTypedJSONObject(dec *json.Decoder, typ reflect.Type) error {
	fieldMap := structJSONFieldTypes(typ)
	seenFold := make(map[string]string)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := keyTok.(string)
		if !ok {
			return errors.New("expected JSON object key")
		}
		folded := simpleFoldCanonical(key)
		if prev, exists := seenFold[folded]; exists {
			if prev == key {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			return fmt.Errorf("case-aliased duplicate JSON key %q (conflicts with %q)", key, prev)
		}
		seenFold[folded] = key
		var childType reflect.Type
		if fieldMap != nil {
			ft, known := fieldMap[key]
			if !known {
				return fmt.Errorf("unknown or non-canonical JSON key %q", key)
			}
			childType = ft
		}
		if err := checkTypedJSONValue(dec, childType); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

func checkTypedJSONArray(dec *json.Decoder, typ reflect.Type) error {
	var elemType reflect.Type
	if typ != nil && (typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array) {
		elemType = typ.Elem()
	}
	for dec.More() {
		if err := checkTypedJSONValue(dec, elemType); err != nil {
			return err
		}
	}
	_, err := dec.Token()
	return err
}

func structJSONFieldTypes(typ reflect.Type) map[string]reflect.Type {
	if typ == nil || typ.Kind() != reflect.Struct {
		return nil
	}
	fields := make(map[string]reflect.Type, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

func validateStrictID(label, value string) error {
	if value == "" || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s is required", label)
	}
	if value != strings.TrimSpace(value) {
		return fmt.Errorf("%s %q must not have leading or trailing whitespace", label, value)
	}
	return nil
}

func validatePilotManifestStructure(m *PilotManifest) error {
	if m.SchemaVersion != PilotSchemaVersion {
		return fmt.Errorf("unsupported schema_version %q (expected %q)", m.SchemaVersion, PilotSchemaVersion)
	}
	if err := validateStrictID("pilot_id", m.PilotID); err != nil {
		return err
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
	if err := validateStrictID("invariants.project", inv.Project); err != nil {
		return err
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
	for i := range pairs {
		pair := &pairs[i]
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
		for j := range pair.Goals {
			if err := validatePilotGoal(pair.PairID, &pair.Goals[j], seenArms, &uniq); err != nil {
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

func validatePilotGoal(pairID int, goal *PilotGoal, seenArms map[string]struct{}, uniq *pilotUniquenessSet) error {
	if err := validateStrictID(fmt.Sprintf("pair %d goal_id", pairID), goal.GoalID); err != nil {
		return err
	}
	if _, dup := uniq.goalIDs[goal.GoalID]; dup {
		return fmt.Errorf("duplicate goal_id %q", goal.GoalID)
	}
	uniq.goalIDs[goal.GoalID] = struct{}{}
	if goal.Arm != PilotArmBaseline && goal.Arm != PilotArmSelfCheck {
		return fmt.Errorf("goal %q: invalid arm %q", goal.GoalID, goal.Arm)
	}
	if _, dup := seenArms[goal.Arm]; dup {
		return fmt.Errorf("pair %d: duplicate arm %q", pairID, goal.Arm)
	}
	seenArms[goal.Arm] = struct{}{}
	if strings.TrimSpace(goal.AcceptanceBound) == "" {
		return fmt.Errorf("goal %q: acceptance_boundary is required", goal.GoalID)
	}
	if !isValidPilotOutcome(goal.Outcome) {
		return fmt.Errorf("goal %q: invalid outcome %q", goal.GoalID, goal.Outcome)
	}
	for _, expID := range goal.ExpectedRequestIDs {
		if err := validateStrictID(fmt.Sprintf("goal %q expected_request_ids entry", goal.GoalID), expID); err != nil {
			return err
		}
	}
	if err := validatePilotGoalNumericFields(*goal); err != nil {
		return err
	}
	if len(goal.Attempts) == 0 {
		return fmt.Errorf("goal %q: attempts must be non-empty", goal.GoalID)
	}
	reviewAttemptRounds := make(map[string]*int)
	for i := range goal.Attempts {
		if err := validatePilotAttempt(goal.GoalID, &goal.Attempts[i], uniq); err != nil {
			return err
		}
		if goal.Attempts[i].Kind == PilotAttemptReviewRound {
			reviewAttemptRounds[goal.Attempts[i].AttemptID] = goal.Attempts[i].Round
		}
	}
	seenReturnKeys := make(map[string]struct{}, len(goal.ReviewReturns))
	for _, ret := range goal.ReviewReturns {
		if err := validatePilotReviewReturn(goal.GoalID, ret, reviewAttemptRounds, seenReturnKeys); err != nil {
			return err
		}
	}
	return nil
}

func validatePilotGoalNumericFields(goal PilotGoal) error {
	if goal.OwnerManualMS != nil && *goal.OwnerManualMS < 0 {
		return fmt.Errorf("goal %q: owner_manual_ms must be >= 0", goal.GoalID)
	}
	if goal.TotalAcceptanceMS != nil && *goal.TotalAcceptanceMS < 0 {
		return fmt.Errorf("goal %q: total_acceptance_ms must be >= 0", goal.GoalID)
	}
	if goal.RoundsToAccept != nil && *goal.RoundsToAccept < 1 {
		return fmt.Errorf("goal %q: rounds_to_accept must be >= 1", goal.GoalID)
	}
	if goal.PostAcceptance7d.MissedMajorOrCritical != nil && *goal.PostAcceptance7d.MissedMajorOrCritical < 0 {
		return fmt.Errorf("goal %q: missed_major_or_critical must be >= 0", goal.GoalID)
	}
	return nil
}

func validatePilotAttempt(goalID string, att *PilotAttempt, uniq *pilotUniquenessSet) error {
	if err := validateStrictID(fmt.Sprintf("goal %q attempt_id", goalID), att.AttemptID); err != nil {
		return err
	}
	if _, dup := uniq.attemptIDs[att.AttemptID]; dup {
		return fmt.Errorf("duplicate attempt_id %q", att.AttemptID)
	}
	uniq.attemptIDs[att.AttemptID] = struct{}{}
	if !isValidPilotAttemptKind(att.Kind) {
		return fmt.Errorf("goal %q attempt %q: invalid kind %q", goalID, att.AttemptID, att.Kind)
	}
	if !isValidPilotAttemptStatus(att.Status) {
		return fmt.Errorf("goal %q attempt %q: invalid status %q", goalID, att.AttemptID, att.Status)
	}
	if err := validatePilotAttemptIdentity(goalID, *att, uniq); err != nil {
		return err
	}
	if att.Turns != nil && *att.Turns < 0 {
		return fmt.Errorf("goal %q attempt %q: turns must be >= 0", goalID, att.AttemptID)
	}
	if att.DurationMS != nil && *att.DurationMS < 0 {
		return fmt.Errorf("goal %q attempt %q: duration_ms must be >= 0", goalID, att.AttemptID)
	}
	return validatePilotStageUsage(goalID, att.AttemptID, &att.Usage)
}

func validatePilotAttemptIdentity(goalID string, att PilotAttempt, uniq *pilotUniquenessSet) error {
	switch att.Kind {
	case PilotAttemptACPRequest:
		if err := validateStrictID(fmt.Sprintf("goal %q attempt %q request_id", goalID, att.AttemptID), att.RequestID); err != nil {
			return err
		}
		if att.ReviewTask != "" || att.ReviewRun != "" || att.Round != nil {
			return fmt.Errorf("goal %q attempt %q: acp_request must not set review_task/review_run/round", goalID, att.AttemptID)
		}
		if prev, dup := uniq.acpRequestIDs[att.RequestID]; dup {
			return fmt.Errorf("duplicate acp_request request_id %q (attempts %q and %q)", att.RequestID, prev, att.AttemptID)
		}
		uniq.acpRequestIDs[att.RequestID] = att.AttemptID
	case PilotAttemptReviewRound:
		return validateReviewRoundIdentity(goalID, att, uniq)
	case PilotAttemptManualFollowup:
		if att.RequestID != "" || att.ReviewTask != "" || att.ReviewRun != "" || att.Round != nil {
			return fmt.Errorf("goal %q attempt %q: manual_followup must not set request_id/review_task/review_run/round", goalID, att.AttemptID)
		}
	}
	return nil
}

func validateReviewRoundIdentity(goalID string, att PilotAttempt, uniq *pilotUniquenessSet) error {
	if att.Status == PilotAttemptStatusCompleted {
		return fmt.Errorf("goal %q attempt %q: review_round status %q is ambiguous (use passed, failed, blocked, or cancelled)", goalID, att.AttemptID, att.Status)
	}
	if att.RequestID != "" {
		if err := validateStrictID(fmt.Sprintf("goal %q attempt %q request_id", goalID, att.AttemptID), att.RequestID); err != nil {
			return err
		}
	}
	if err := validateStrictID(fmt.Sprintf("goal %q attempt %q review_task", goalID, att.AttemptID), att.ReviewTask); err != nil {
		return err
	}
	if err := validateStrictID(fmt.Sprintf("goal %q attempt %q review_run", goalID, att.AttemptID), att.ReviewRun); err != nil {
		return err
	}
	if att.Round != nil && *att.Round < 1 {
		return fmt.Errorf("goal %q attempt %q: review_round round must be >= 1", goalID, att.AttemptID)
	}
	key := att.ReviewTask + "\x00" + att.ReviewRun
	if prev, dup := uniq.reviewRuns[key]; dup {
		return fmt.Errorf("duplicate review_round (%q, %q) across attempts %q and %q", att.ReviewTask, att.ReviewRun, prev, att.AttemptID)
	}
	uniq.reviewRuns[key] = att.AttemptID
	return nil
}

func validatePilotStageUsage(goalID, attemptID string, u *PilotStageUsage) error {
	switch u.TokenAccountingBasis {
	case PilotAccountingUncachedSplitVerified, PilotAccountingAggregateOnly, PilotAccountingUnknown:
	default:
		return fmt.Errorf("goal %q attempt %q: invalid token_accounting_basis %q", goalID, attemptID, u.TokenAccountingBasis)
	}
	orderedCounters := []struct {
		name string
		ptr  *int64
	}{
		{"input_uncached", u.InputUncached},
		{"output", u.Output},
		{"cache_read", u.CacheRead},
		{"cache_write", u.CacheWrite},
		{"thought", u.Thought},
		{"total", u.Total},
	}
	for _, c := range orderedCounters {
		if c.ptr != nil && *c.ptr < 0 {
			return fmt.Errorf("goal %q attempt %q: usage.%s must be >= 0", goalID, attemptID, c.name)
		}
	}
	if u.ReportedTurns < 0 || u.MissingTurns < 0 || u.TotalTurns < 0 {
		return fmt.Errorf("goal %q attempt %q: turn counts must be >= 0", goalID, attemptID)
	}
	if int64(u.ReportedTurns)+int64(u.MissingTurns) != int64(u.TotalTurns) {
		return fmt.Errorf("goal %q attempt %q: reported_turns (%d) + missing_turns (%d) != total_turns (%d)",
			goalID, attemptID, u.ReportedTurns, u.MissingTurns, u.TotalTurns)
	}
	return validatePilotCostRecords(goalID, attemptID, u.CostByCurrency)
}

func validatePilotCostRecords(goalID, attemptID string, costs []PilotCostRecord) error {
	seenCur := make(map[string]struct{}, len(costs))
	for i := range costs {
		cur := strings.ToUpper(strings.TrimSpace(costs[i].Currency))
		if cur == "" {
			return fmt.Errorf("goal %q attempt %q: cost currency must be non-empty", goalID, attemptID)
		}
		costs[i].Currency = cur
		if _, dup := seenCur[cur]; dup {
			return fmt.Errorf("goal %q attempt %q: duplicate cost currency %q", goalID, attemptID, cur)
		}
		seenCur[cur] = struct{}{}
		if costs[i].Amount != nil && *costs[i].Amount < 0 {
			return fmt.Errorf("goal %q attempt %q: cost amount for %s must be >= 0", goalID, attemptID, cur)
		}
		if costs[i].ReportedTurns < 0 || costs[i].MissingTurns < 0 || costs[i].TotalTurns < 0 ||
			int64(costs[i].ReportedTurns)+int64(costs[i].MissingTurns) != int64(costs[i].TotalTurns) {
			return fmt.Errorf("goal %q attempt %q: inconsistent cost turn counts for %s", goalID, attemptID, cur)
		}
	}
	return nil
}

func validatePilotReviewReturn(goalID string, ret PilotReviewReturn, reviewAttemptRounds map[string]*int, seenKeys map[string]struct{}) error {
	if ret.Round < 1 {
		return fmt.Errorf("goal %q: review return round must be >= 1", goalID)
	}
	if err := validateStrictID(fmt.Sprintf("goal %q review return attempt_id", goalID), ret.AttemptID); err != nil {
		return err
	}
	attRound, ok := reviewAttemptRounds[ret.AttemptID]
	if !ok {
		return fmt.Errorf("goal %q finding %q: attempt_id %q does not match any review_round attempt on this goal", goalID, ret.FindingID, ret.AttemptID)
	}
	if attRound != nil && *attRound != ret.Round {
		return fmt.Errorf("goal %q finding %q: return round %d != attempt %q round %d", goalID, ret.FindingID, ret.Round, ret.AttemptID, *attRound)
	}
	if err := validateStrictID(fmt.Sprintf("goal %q review return finding_id", goalID), ret.FindingID); err != nil {
		return err
	}
	if err := validateStrictID(fmt.Sprintf("goal %q review return rule_id", goalID), ret.RuleID); err != nil {
		return err
	}
	dedupKey := ret.AttemptID + "\x00" + ret.FindingID
	if _, dup := seenKeys[dedupKey]; dup {
		return fmt.Errorf("goal %q: duplicate review return finding_id %q on attempt %q", goalID, ret.FindingID, ret.AttemptID)
	}
	seenKeys[dedupKey] = struct{}{}
	if strings.TrimSpace(ret.Condition) == "" || strings.TrimSpace(ret.ObservedFailure) == "" || strings.TrimSpace(ret.Reproduction) == "" {
		return fmt.Errorf("goal %q finding %q: condition, observed_failure, and reproduction are required", goalID, ret.FindingID)
	}
	switch ret.Classification {
	case PilotReturnRepeat, PilotReturnSameRuleOtherCase, PilotReturnNewDefect:
		return nil
	default:
		return fmt.Errorf("goal %q finding %q: invalid classification %q", goalID, ret.FindingID, ret.Classification)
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
