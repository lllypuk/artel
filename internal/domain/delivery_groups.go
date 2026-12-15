package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// DeliveryGroupingMode selects how a project or explicit delivery group turns
// accepted request revisions into one or more pull requests.
type DeliveryGroupingMode string

// DeliveryGroupingStrategy records the concrete grouping plan resolved for a
// delivery group.
type DeliveryGroupingStrategy string

// DeliveryGroupSelectionKind records how the owner explicitly bounded a
// delivery group. Concurrent execution alone never groups requests implicitly.
type DeliveryGroupSelectionKind string

// DeliveryDecisionSource records whether a grouping decision was made by an
// agent (within project rules) or explicitly by the owner.
type DeliveryDecisionSource string

// DeliveryUnitAssemblyOutcome records the outcome of local Git preparation for
// a delivery unit.
type DeliveryUnitAssemblyOutcome string

const (
	DeliveryGroupingModeSinglePR    DeliveryGroupingMode = "single_pr"
	DeliveryGroupingModeSeparatePRs DeliveryGroupingMode = "separate_prs"
	DeliveryGroupingModeAuto        DeliveryGroupingMode = "auto"

	DeliveryGroupingStrategySinglePR    DeliveryGroupingStrategy = "single_pr"
	DeliveryGroupingStrategySeparatePRs DeliveryGroupingStrategy = "separate_prs"
	DeliveryGroupingStrategyPartitioned DeliveryGroupingStrategy = "partitioned"

	DeliveryGroupSelectionGoal        DeliveryGroupSelectionKind = "goal"
	DeliveryGroupSelectionRequestList DeliveryGroupSelectionKind = "request_list"

	DeliveryDecisionSourceAgent DeliveryDecisionSource = "agent"
	DeliveryDecisionSourceOwner DeliveryDecisionSource = "owner"

	DeliveryGroupDecisionFixed    = "fixed"
	DeliveryGroupDecisionAwaiting = "awaiting_decision"
	DeliveryGroupDecisionDecided  = "decided"

	DeliveryMemberReadinessReady   = "ready"
	DeliveryMemberReadinessPending = "pending"
	DeliveryMemberReadinessBlocked = "blocked"

	DeliveryUnitAssemblyPending          = "pending"
	DeliveryUnitAssemblyAssembled        = "assembled"
	DeliveryUnitAssemblyConflict         = "conflict"
	DeliveryUnitAssemblyOutcomeAssembled = DeliveryUnitAssemblyOutcome("assembled")
	DeliveryUnitAssemblyOutcomeConflict  = DeliveryUnitAssemblyOutcome("conflict")

	DeliveryUnitAssemblyKindDirectRequest    = "direct_request"
	DeliveryUnitAssemblyKindCombined         = "combined"
	DeliveryUnitAssemblyKindRebased          = "rebased"
	DeliveryUnitAssemblyKindConflictResolved = "conflict_resolved"

	DeliveryUnitVerificationNotReady = "not_ready"
	DeliveryUnitVerificationAwaiting = "awaiting_verification"
	DeliveryUnitVerificationStale    = "stale"
	DeliveryUnitVerificationVerified = "verified"

	DeliveryUnitReadinessBlockedMember        = "blocked_member"
	DeliveryUnitReadinessWaitingMembers       = "waiting_members"
	DeliveryUnitReadinessBlockedDependency    = "blocked_dependency"
	DeliveryUnitReadinessWaitingDependency    = "waiting_dependency"
	DeliveryUnitReadinessConflict             = "conflict"
	DeliveryUnitReadinessReadyToAssemble      = "ready_to_assemble"
	DeliveryUnitReadinessAwaitingVerification = "awaiting_verification"
	DeliveryUnitReadinessBaseDrifted          = "base_drifted"
	DeliveryUnitReadinessGitDrift             = "git_drift"
	DeliveryUnitReadinessReady                = "ready"

	DeliveryGroupStatusAwaitingDecision = "awaiting_decision"
	DeliveryGroupStatusBlocked          = "blocked"
	DeliveryGroupStatusWaiting          = "waiting"
	DeliveryGroupStatusPartialReady     = "partial_ready"
	DeliveryGroupStatusReady            = "ready"
	DeliveryGroupStatusDelivering       = "delivering"
	DeliveryGroupStatusUnknown          = "unknown"
	DeliveryGroupStatusCompleted        = "completed"

	DefaultDeliveryTargetBranch = "main"

	DeliveryGroupDecisionPacketSchema   = "artel.delivery_group_decision_packet.v1"
	DeliveryGroupDecisionResponseSchema = "artel.delivery_group_decision_response.v1"
)

// AllDeliveryGroupingModes returns the canonical ordering of grouping modes.
func AllDeliveryGroupingModes() []DeliveryGroupingMode {
	return []DeliveryGroupingMode{
		DeliveryGroupingModeSinglePR,
		DeliveryGroupingModeSeparatePRs,
		DeliveryGroupingModeAuto,
	}
}

// ValidDeliveryGroupingMode reports whether mode is a supported grouping mode.
func ValidDeliveryGroupingMode(mode DeliveryGroupingMode) bool {
	switch mode {
	case DeliveryGroupingModeSinglePR, DeliveryGroupingModeSeparatePRs, DeliveryGroupingModeAuto:
		return true
	default:
		return false
	}
}

// ValidDeliveryGroupingStrategy reports whether strategy is a supported
// resolved grouping strategy.
func ValidDeliveryGroupingStrategy(strategy DeliveryGroupingStrategy) bool {
	switch strategy {
	case DeliveryGroupingStrategySinglePR, DeliveryGroupingStrategySeparatePRs, DeliveryGroupingStrategyPartitioned:
		return true
	default:
		return false
	}
}

// ValidDeliveryGroupSelectionKind reports whether kind is an explicit group
// boundary selection mode.
func ValidDeliveryGroupSelectionKind(kind DeliveryGroupSelectionKind) bool {
	return kind == DeliveryGroupSelectionGoal || kind == DeliveryGroupSelectionRequestList
}

// ValidDeliveryDecisionSource reports whether source is a valid decision source.
func ValidDeliveryDecisionSource(source DeliveryDecisionSource) bool {
	return source == DeliveryDecisionSourceAgent || source == DeliveryDecisionSourceOwner
}

// ValidDeliveryUnitAssemblyOutcome reports whether outcome is a valid local
// Git assembly outcome.
func ValidDeliveryUnitAssemblyOutcome(outcome DeliveryUnitAssemblyOutcome) bool {
	return outcome == DeliveryUnitAssemblyOutcomeAssembled || outcome == DeliveryUnitAssemblyOutcomeConflict
}

// ValidDeliveryGoalID validates an explicit, project-scoped shared delivery
// goal identifier attached to requests (accepts canonical UUIDs and lowercase
// slug identifiers up to 128 bytes without whitespace or control characters).
func ValidDeliveryGoalID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i, r := range id {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		isSep := r == '-' || r == '_' || r == '.'
		if !isAlphaNum && (!isSep || i == 0) {
			return false
		}
	}
	return true
}

// AuthorizeDeliveryGroupActor enforces strict single-request grant isolation:
// cross-request delivery group operations and grouping policy updates are
// exclusively owner operations; coordinator and developer grants are denied.
func AuthorizeDeliveryGroupActor(actor string) error {
	if actor != RequestOwner {
		return &Error{
			Code:    "forbidden",
			Message: "owner credential required for delivery group operation",
		}
	}
	return nil
}

// ValidDeliveryBranchName validates a safe local Git branch name (without
// refs/heads/ prefix) for target or delivery branches.
func ValidDeliveryBranchName(name string) bool {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) || strings.TrimSpace(name) != name {
		return false
	}
	if strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || name == "@" {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if !validDeliveryBranchSegment(seg) {
			return false
		}
	}
	return validDeliveryBranchChars(name)
}

func validDeliveryBranchSegment(seg string) bool {
	return seg != "" && !strings.HasPrefix(seg, ".") && !strings.HasSuffix(seg, ".") && !strings.HasSuffix(seg, ".lock")
}

func validDeliveryBranchChars(name string) bool {
	for _, r := range name {
		if r <= 0x20 || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	return true
}

// NormalizeAllowedGroupingModes validates and canonicalizes a non-empty set of
// project-allowed grouping modes into stable order.
func NormalizeAllowedGroupingModes(modes []DeliveryGroupingMode) ([]DeliveryGroupingMode, error) {
	if len(modes) == 0 {
		return nil, Invalid("at least one allowed grouping mode is required")
	}
	seen := make(map[DeliveryGroupingMode]bool, len(modes))
	for _, m := range modes {
		if !ValidDeliveryGroupingMode(m) {
			return nil, Invalid("unsupported delivery grouping mode")
		}
		if seen[m] {
			return nil, Invalid("duplicate delivery grouping mode")
		}
		seen[m] = true
	}
	out := make([]DeliveryGroupingMode, 0, len(seen))
	for _, canonical := range AllDeliveryGroupingModes() {
		if seen[canonical] {
			out = append(out, canonical)
		}
	}
	return out, nil
}

// ProjectDeliveryGroupingPolicy holds owner-configured PR grouping mode bounds
// for a project. It never grants external delivery permissions; those live
// solely in ProjectDeliveryPolicy and RequestDeliveryPolicy (Epic 8).
type ProjectDeliveryGroupingPolicy struct {
	ProjectID                      string                 `json:"project_id"`
	DefaultMode                    DeliveryGroupingMode   `json:"default_mode"`
	AllowedModes                   []DeliveryGroupingMode `json:"allowed_modes"`
	Version                        int64                  `json:"version"`
	UpdatedAt                      string                 `json:"updated_at,omitempty"`
	RuntimeExternalDeliveryEnabled bool                   `json:"runtime_external_delivery_enabled"`
	RuntimeDeliveryScope           string                 `json:"runtime_delivery_scope"`
}

// DefaultProjectDeliveryGroupingPolicy returns the default grouping policy for
// a project when no explicit override has been saved yet.
func DefaultProjectDeliveryGroupingPolicy(projectID string) ProjectDeliveryGroupingPolicy {
	return ProjectDeliveryGroupingPolicy{
		ProjectID:                      projectID,
		DefaultMode:                    DeliveryGroupingModeAuto,
		AllowedModes:                   AllDeliveryGroupingModes(),
		Version:                        0,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           RuntimeDeliveryScopeLocal,
	}
}

// AllowsMode reports whether requested is permitted by the project's grouping policy.
func (p ProjectDeliveryGroupingPolicy) AllowsMode(requested DeliveryGroupingMode) bool {
	return ValidDeliveryGroupingMode(requested) && slices.Contains(p.AllowedModes, requested)
}

// AllowsAutoOutcome reports whether an auto-mode decision producing combined
// and/or multiple PR units is permitted within the project's allowed modes.
// When the project lists only ["auto"], both combined and separate outcomes are
// permitted. When concrete modes are also listed alongside "auto", each outcome
// shape requires its corresponding concrete mode to remain allowed.
func (p ProjectDeliveryGroupingPolicy) AllowsAutoOutcome(hasCombinedUnit, hasMultipleUnits bool) bool {
	if !p.AllowsMode(DeliveryGroupingModeAuto) {
		return false
	}
	hasSingle := slices.Contains(p.AllowedModes, DeliveryGroupingModeSinglePR)
	hasSeparate := slices.Contains(p.AllowedModes, DeliveryGroupingModeSeparatePRs)
	if !hasSingle && !hasSeparate {
		return true
	}
	if hasCombinedUnit && !hasSingle {
		return false
	}
	if hasMultipleUnits && !hasSeparate {
		return false
	}
	return true
}

// DeliveryPermissionDenial identifies one request whose narrowing denies an action.
type DeliveryPermissionDenial struct {
	Action    DeliveryAction `json:"action"`
	RequestID string         `json:"request_id"`
}

// EffectiveDeliveryGroupPermissions reports the live intersection of current
// project delivery permissions and all included requests' narrowing limits.
type EffectiveDeliveryGroupPermissions struct {
	ProjectPolicy                  DeliveryPermissions        `json:"project_policy"`
	ProjectPolicyVersion           int64                      `json:"project_policy_version"`
	Effective                      DeliveryPermissions        `json:"effective"`
	DeniedByProject                []DeliveryAction           `json:"denied_by_project"`
	DeniedByRequests               []DeliveryPermissionDenial `json:"denied_by_requests"`
	ClampedByProject               []DeliveryAction           `json:"clamped_by_project"`
	RuntimeExternalDeliveryEnabled bool                       `json:"runtime_external_delivery_enabled"`
	RuntimeDeliveryScope           string                     `json:"runtime_delivery_scope"`
}

// IntersectDeliveryPolicies computes the live effective permissions across a
// project policy and a non-empty set of member request policies, preserving
// diagnostic explanations for every denied or clamped action.
func IntersectDeliveryPolicies(project ProjectDeliveryPolicy, members []RequestDeliveryPolicy) EffectiveDeliveryGroupPermissions {
	effective := project.Permissions
	deniedByProject := []DeliveryAction{}
	for _, action := range AllDeliveryActions() {
		if !project.Permissions.Allows(action) {
			deniedByProject = append(deniedByProject, action)
		}
	}
	deniedByRequests := []DeliveryPermissionDenial{}
	clampedSet := make(map[DeliveryAction]bool)
	for _, m := range members {
		effective = effective.Intersect(m.Effective)
		for _, c := range m.ClampedByProject {
			clampedSet[c] = true
		}
		for _, action := range AllDeliveryActions() {
			if project.Permissions.Allows(action) && !m.Effective.Allows(action) {
				deniedByRequests = append(deniedByRequests, DeliveryPermissionDenial{
					Action:    action,
					RequestID: m.RequestID,
				})
			}
		}
	}
	clamped := []DeliveryAction{}
	for _, action := range AllDeliveryActions() {
		if clampedSet[action] {
			clamped = append(clamped, action)
		}
	}
	return EffectiveDeliveryGroupPermissions{
		ProjectPolicy:                  project.Permissions,
		ProjectPolicyVersion:           project.Version,
		Effective:                      effective,
		DeniedByProject:                deniedByProject,
		DeniedByRequests:               deniedByRequests,
		ClampedByProject:               clamped,
		RuntimeExternalDeliveryEnabled: false,
		RuntimeDeliveryScope:           RuntimeDeliveryScopeLocal,
	}
}

// DeliveryGroupMemberSpec defines one explicit member request and its declared
// dependencies on other members within the same delivery group.
type DeliveryGroupMemberSpec struct {
	RequestID string   `json:"request_id"`
	DependsOn []string `json:"depends_on,omitempty"`
}

// DeliveryUnitPartitionSpec defines one planned PR unit when resolving an
// auto-mode group with explicit partitioned subsets.
type DeliveryUnitPartitionSpec struct {
	UnitKey    string   `json:"unit_key,omitempty"`
	RequestIDs []string `json:"request_ids"`
}

// PlannedDeliveryUnit is the validated, topologically ordered unit layout
// computed from explicit group members, dependencies, and strategy.
type PlannedDeliveryUnit struct {
	UnitKey        string
	MergeOrder     int
	DependsOnUnits []string
	RequestIDs     []string
}

// ValidateMemberDependencies verifies that member request IDs are unique, every
// declared dependency references another member in the same group without
// duplicates or self-loops, and the dependency graph is acyclic. It returns
// member IDs in deterministic topological order (dependencies before dependents).
func ValidateMemberDependencies(members []DeliveryGroupMemberSpec) ([]string, error) {
	if len(members) == 0 {
		return nil, Invalid("delivery group requires at least one explicit request")
	}
	orderIndex := make(map[string]int, len(members))
	depsByReq := make(map[string][]string, len(members))
	for i, m := range members {
		if m.RequestID == "" {
			return nil, Invalid("member request_id is required")
		}
		if _, dup := orderIndex[m.RequestID]; dup {
			return nil, Invalid("duplicate member request_id in delivery group")
		}
		orderIndex[m.RequestID] = i
	}
	for _, m := range members {
		seenDep := make(map[string]bool, len(m.DependsOn))
		deps := make([]string, 0, len(m.DependsOn))
		for _, dep := range m.DependsOn {
			if dep == m.RequestID {
				return nil, Invalid("request cannot depend on itself")
			}
			if _, ok := orderIndex[dep]; !ok {
				return nil, Invalid("member dependency must belong to the same delivery group")
			}
			if seenDep[dep] {
				return nil, Invalid("duplicate dependency on delivery group member")
			}
			seenDep[dep] = true
			deps = append(deps, dep)
		}
		depsByReq[m.RequestID] = deps
	}
	return topoSortNodes(members, depsByReq, orderIndex)
}

func topoSortNodes(members []DeliveryGroupMemberSpec, depsByReq map[string][]string, orderIndex map[string]int) ([]string, error) {
	inDegree := make(map[string]int, len(members))
	dependents := make(map[string][]string, len(members))
	for _, m := range members {
		inDegree[m.RequestID] = len(depsByReq[m.RequestID])
		for _, dep := range depsByReq[m.RequestID] {
			dependents[dep] = append(dependents[dep], m.RequestID)
		}
	}
	ready := make([]string, 0, len(members))
	for _, m := range members {
		if inDegree[m.RequestID] == 0 {
			ready = append(ready, m.RequestID)
		}
	}
	ordered := make([]string, 0, len(members))
	for len(ready) > 0 {
		slices.SortFunc(ready, func(a, b string) int {
			return orderIndex[a] - orderIndex[b]
		})
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, cur)
		for _, next := range dependents[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				ready = append(ready, next)
			}
		}
	}
	if len(ordered) != len(members) {
		return nil, Invalid("cyclic dependency among delivery group members")
	}
	return ordered, nil
}

// PlanDeliveryUnits materializes a deterministic, acyclic, topologically
// ordered set of PR units for strategy and members. Dependent requests either
// share a unit (joint verification) or induce a strict merge order between
// their units. Cross-unit dependency cycles are rejected.
func PlanDeliveryUnits(
	members []DeliveryGroupMemberSpec,
	strategy DeliveryGroupingStrategy,
	partition []DeliveryUnitPartitionSpec,
) ([]PlannedDeliveryUnit, error) {
	topoMembers, err := ValidateMemberDependencies(members)
	if err != nil {
		return nil, err
	}
	if !ValidDeliveryGroupingStrategy(strategy) {
		return nil, Invalid("unsupported delivery grouping strategy")
	}
	memberPos := make(map[string]int, len(topoMembers))
	for i, id := range topoMembers {
		memberPos[id] = i
	}
	depsByReq := make(map[string][]string, len(members))
	for _, m := range members {
		depsByReq[m.RequestID] = append([]string{}, m.DependsOn...)
	}

	rawUnits, err := buildRawUnitPartition(topoMembers, strategy, partition, memberPos)
	if err != nil {
		return nil, err
	}
	return orderPlannedUnits(rawUnits, depsByReq)
}

func buildRawUnitPartition(
	topoMembers []string,
	strategy DeliveryGroupingStrategy,
	partition []DeliveryUnitPartitionSpec,
	memberPos map[string]int,
) ([]DeliveryUnitPartitionSpec, error) {
	switch strategy {
	case DeliveryGroupingStrategySinglePR:
		if len(partition) != 0 {
			return nil, Invalid("explicit unit partition is only allowed for partitioned strategy")
		}
		return []DeliveryUnitPartitionSpec{{UnitKey: "pr-1", RequestIDs: append([]string{}, topoMembers...)}}, nil
	case DeliveryGroupingStrategySeparatePRs:
		if len(partition) != 0 {
			return nil, Invalid("explicit unit partition is only allowed for partitioned strategy")
		}
		out := make([]DeliveryUnitPartitionSpec, 0, len(topoMembers))
		for i, id := range topoMembers {
			out = append(out, DeliveryUnitPartitionSpec{
				UnitKey:    formatUnitKey(i + 1),
				RequestIDs: []string{id},
			})
		}
		return out, nil
	case DeliveryGroupingStrategyPartitioned:
		return validateExplicitPartition(topoMembers, partition, memberPos)
	default:
		return nil, Invalid("unsupported delivery grouping strategy")
	}
}

func validateExplicitPartition(
	topoMembers []string,
	partition []DeliveryUnitPartitionSpec,
	memberPos map[string]int,
) ([]DeliveryUnitPartitionSpec, error) {
	if len(partition) == 0 {
		return nil, Invalid("partitioned strategy requires at least one unit")
	}
	assigned := make(map[string]bool, len(topoMembers))
	seenKeys := make(map[string]bool, len(partition))
	out := make([]DeliveryUnitPartitionSpec, 0, len(partition))
	for i, u := range partition {
		if len(u.RequestIDs) == 0 {
			return nil, Invalid("each delivery unit must include at least one request")
		}
		key := strings.TrimSpace(u.UnitKey)
		if key == "" {
			key = formatUnitKey(i + 1)
		}
		if !validUnitKey(key) {
			return nil, Invalid("invalid delivery unit key")
		}
		if seenKeys[key] {
			return nil, Invalid("duplicate delivery unit key")
		}
		seenKeys[key] = true
		reqs := make([]string, 0, len(u.RequestIDs))
		for _, rid := range u.RequestIDs {
			if _, ok := memberPos[rid]; !ok {
				return nil, Invalid("delivery unit references request outside group")
			}
			if assigned[rid] {
				return nil, Invalid("request assigned to more than one delivery unit")
			}
			assigned[rid] = true
			reqs = append(reqs, rid)
		}
		slices.SortFunc(reqs, func(a, b string) int {
			return memberPos[a] - memberPos[b]
		})
		out = append(out, DeliveryUnitPartitionSpec{UnitKey: key, RequestIDs: reqs})
	}
	if len(assigned) != len(topoMembers) {
		return nil, Invalid("delivery unit partition must cover every member request in the group")
	}
	return out, nil
}

func orderPlannedUnits(rawUnits []DeliveryUnitPartitionSpec, depsByReq map[string][]string) ([]PlannedDeliveryUnit, error) {
	reqToUnit := make(map[string]string)
	unitIndex := make(map[string]int, len(rawUnits))
	unitsByKey := make(map[string]DeliveryUnitPartitionSpec, len(rawUnits))
	for i, u := range rawUnits {
		unitIndex[u.UnitKey] = i
		unitsByKey[u.UnitKey] = u
		for _, rid := range u.RequestIDs {
			reqToUnit[rid] = u.UnitKey
		}
	}
	unitDeps := make(map[string][]string, len(rawUnits))
	dependents := make(map[string][]string, len(rawUnits))
	inDegree := make(map[string]int, len(rawUnits))
	for _, u := range rawUnits {
		seenDep := make(map[string]bool)
		deps := []string{}
		for _, rid := range u.RequestIDs {
			for _, depReq := range depsByReq[rid] {
				depUnit := reqToUnit[depReq]
				if depUnit == u.UnitKey || seenDep[depUnit] {
					continue
				}
				seenDep[depUnit] = true
				deps = append(deps, depUnit)
			}
		}
		slices.SortFunc(deps, func(a, b string) int {
			return unitIndex[a] - unitIndex[b]
		})
		unitDeps[u.UnitKey] = deps
		inDegree[u.UnitKey] = len(deps)
		for _, depUnit := range deps {
			dependents[depUnit] = append(dependents[depUnit], u.UnitKey)
		}
	}

	ready := make([]string, 0, len(rawUnits))
	for _, u := range rawUnits {
		if inDegree[u.UnitKey] == 0 {
			ready = append(ready, u.UnitKey)
		}
	}
	ordered := make([]PlannedDeliveryUnit, 0, len(rawUnits))
	for len(ready) > 0 {
		slices.SortFunc(ready, func(a, b string) int {
			return unitIndex[a] - unitIndex[b]
		})
		cur := ready[0]
		ready = ready[1:]
		ordered = append(ordered, PlannedDeliveryUnit{
			UnitKey:        cur,
			MergeOrder:     len(ordered) + 1,
			DependsOnUnits: unitDeps[cur],
			RequestIDs:     unitsByKey[cur].RequestIDs,
		})
		for _, next := range dependents[cur] {
			inDegree[next]--
			if inDegree[next] == 0 {
				ready = append(ready, next)
			}
		}
	}
	if len(ordered) != len(rawUnits) {
		return nil, Invalid("delivery unit partition introduces cyclic dependency between PR units")
	}
	return ordered, nil
}

func formatUnitKey(n int) string {
	const digits = "0123456789"
	if n <= 0 {
		return "pr-0"
	}
	buf := [20]byte{}
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = digits[n%10]
		n /= 10
	}
	return "pr-" + string(buf[i:])
}

func validUnitKey(key string) bool {
	if key == "" || len(key) > 64 {
		return false
	}
	for i, r := range key {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		isSep := r == '-' || r == '_'
		if !isAlphaNum && (!isSep || i == 0) {
			return false
		}
	}
	return true
}

// DeliveryUnitVerification records real verification evidence (checks and, when
// mandatory, revmux review) bound strictly to one exact (base_revision,
// head_revision) pair for a delivery unit.
type DeliveryUnitVerification struct {
	ID            string `json:"id"`
	UnitID        string `json:"unit_id"`
	BaseRevision  string `json:"base_revision"`
	HeadRevision  string `json:"head_revision"`
	ChecksPassed  bool   `json:"checks_passed"`
	ChecksSummary string `json:"checks_summary,omitempty"`
	ReviewPassed  bool   `json:"review_passed"`
	ReviewRef     string `json:"review_ref,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// DeliveryUnitVerificationInput supplies the exact assembled state and recorded
// evidence used to evaluate whether a delivery unit is genuinely verified.
type DeliveryUnitVerificationInput struct {
	AssemblyState        string
	AssemblyKind         string
	HadConflict          bool
	BaseRevision         string
	AssembledRevision    string
	MemberCount          int
	DirectSingleVerified bool
	ReviewRequired       bool
	Evidences            []DeliveryUnitVerification
}

// DeliveryUnitVerificationEvaluation is the deterministic verdict for a unit's
// verification state. Combined, rebased, or conflict-resolved revisions NEVER
// inherit single-request or old-base reviews.
type DeliveryUnitVerificationEvaluation struct {
	State           string                    `json:"state"`
	Satisfied       bool                      `json:"satisfied"`
	Source          string                    `json:"source,omitempty"`
	MatchedEvidence *DeliveryUnitVerification `json:"matched_evidence,omitempty"`
	MissingReasons  []string                  `json:"missing_reasons"`
}

// EvaluateDeliveryUnitVerification determines whether a unit's current
// (BaseRevision, AssembledRevision) pair has exact, valid verification evidence.
// If explicit unit verification evidence exists for the exact (BaseRevision,
// AssembledRevision) pair, its latest outcome takes precedence over initial
// single-request close status so a failed re-verification always blocks
// delivery until superseded by fresh passing evidence.
func EvaluateDeliveryUnitVerification(in DeliveryUnitVerificationInput) DeliveryUnitVerificationEvaluation {
	if in.AssemblyState != DeliveryUnitAssemblyAssembled || in.BaseRevision == "" || in.AssembledRevision == "" {
		return DeliveryUnitVerificationEvaluation{
			State:          DeliveryUnitVerificationNotReady,
			Satisfied:      false,
			MissingReasons: []string{"unit is not assembled with base_revision and assembled_revision"},
		}
	}

	latestMatching, hadOtherEvidence := findMatchingUnitVerification(in.BaseRevision, in.AssembledRevision, in.Evidences)
	if latestMatching != nil {
		if verificationEvidenceSatisfied(latestMatching, in.ReviewRequired) {
			return DeliveryUnitVerificationEvaluation{
				State:           DeliveryUnitVerificationVerified,
				Satisfied:       true,
				Source:          "unit_verification_evidence",
				MatchedEvidence: latestMatching,
				MissingReasons:  []string{},
			}
		}
		state, missing := missingVerificationState(latestMatching, hadOtherEvidence, in.ReviewRequired)
		return DeliveryUnitVerificationEvaluation{
			State:           state,
			Satisfied:       false,
			MatchedEvidence: latestMatching,
			MissingReasons:  missing,
		}
	}

	if isDirectSingleVerified(in) {
		return DeliveryUnitVerificationEvaluation{
			State:          DeliveryUnitVerificationVerified,
			Satisfied:      true,
			Source:         "single_request_verified",
			MissingReasons: []string{},
		}
	}

	state, missing := missingVerificationState(nil, hadOtherEvidence, in.ReviewRequired)
	return DeliveryUnitVerificationEvaluation{
		State:          state,
		Satisfied:      false,
		MissingReasons: missing,
	}
}

func isDirectSingleVerified(in DeliveryUnitVerificationInput) bool {
	return in.AssemblyKind == DeliveryUnitAssemblyKindDirectRequest &&
		in.MemberCount == 1 &&
		!in.HadConflict &&
		in.DirectSingleVerified
}

func findMatchingUnitVerification(baseRev, headRev string, evidences []DeliveryUnitVerification) (latest *DeliveryUnitVerification, hadOther bool) {
	for i := range evidences {
		ev := evidences[i]
		if ev.BaseRevision == baseRev && ev.HeadRevision == headRev {
			copyEv := ev
			latest = &copyEv
		} else {
			hadOther = true
		}
	}
	return latest, hadOther
}

func verificationEvidenceSatisfied(ev *DeliveryUnitVerification, reviewRequired bool) bool {
	if ev == nil || !ev.ChecksPassed {
		return false
	}
	return !reviewRequired || (ev.ReviewPassed && ev.ReviewRef != "")
}

func missingVerificationState(latest *DeliveryUnitVerification, hadOther, reviewRequired bool) (string, []string) {
	if latest == nil {
		missing := []string{"fresh verification checks required for exact base_revision and assembled_revision"}
		if reviewRequired {
			missing = append(missing, "fresh mandatory revmux review required for exact base_revision and assembled_revision")
		}
		if hadOther {
			return DeliveryUnitVerificationStale, missing
		}
		return DeliveryUnitVerificationAwaiting, missing
	}
	missing := []string{}
	if !latest.ChecksPassed {
		missing = append(missing, "project verification checks have not passed for current assembled_revision")
	}
	if reviewRequired && (!latest.ReviewPassed || latest.ReviewRef == "") {
		missing = append(missing, "mandatory revmux review has not passed for current base_revision and assembled_revision")
	}
	return DeliveryUnitVerificationAwaiting, missing
}

// DeliveryGroup is the durable parent record for an explicitly grouped set of
// requests within one project.
type DeliveryGroup struct {
	Seq                 int64                      `json:"seq"`
	ID                  string                     `json:"id"`
	ProjectID           string                     `json:"project_id"`
	SelectionKind       DeliveryGroupSelectionKind `json:"selection_kind"`
	GoalID              string                     `json:"goal_id,omitempty"`
	Goal                string                     `json:"goal,omitempty"`
	RequestedMode       DeliveryGroupingMode       `json:"requested_mode"`
	TargetBranch        string                     `json:"target_branch"`
	DecisionState       string                     `json:"decision_state"`
	ResolvedStrategy    DeliveryGroupingStrategy   `json:"resolved_strategy,omitempty"`
	DecisionSource      DeliveryDecisionSource     `json:"decision_source,omitempty"`
	DecisionAgentLabel  string                     `json:"decision_agent_label,omitempty"`
	DecisionExplanation string                     `json:"decision_explanation,omitempty"`
	DecidedAt           *string                    `json:"decided_at"`
	Version             int64                      `json:"version"`
	CreatedAt           string                     `json:"created_at"`
	UpdatedAt           string                     `json:"updated_at"`
}

// DeliveryGroupMemberStatus describes one explicit request member of a group
// with live readiness, dependency, revision, and permission diagnostics.
type DeliveryGroupMemberStatus struct {
	RequestID            string              `json:"request_id"`
	RequestState         string              `json:"request_state"`
	Readiness            string              `json:"readiness"`
	BlockedReason        string              `json:"blocked_reason,omitempty"`
	DependsOn            []string            `json:"depends_on"`
	BaseRevision         string              `json:"base_revision,omitempty"`
	VerifiedRevision     string              `json:"verified_revision,omitempty"`
	Branch               string              `json:"branch,omitempty"`
	ReviewRequired       bool                `json:"review_required"`
	ReviewSatisfied      bool                `json:"review_satisfied"`
	EffectivePermissions DeliveryPermissions `json:"effective_permissions"`
}

// DeliveryUnitMember records one request's exact provenance inside a PR unit.
type DeliveryUnitMember struct {
	RequestID              string   `json:"request_id"`
	Position               int      `json:"position"`
	DependsOn              []string `json:"depends_on"`
	SourceBaseRevision     string   `json:"source_base_revision,omitempty"`
	SourceVerifiedRevision string   `json:"source_verified_revision,omitempty"`
	SourceBranch           string   `json:"source_branch,omitempty"`
	SourceReviewRequired   bool     `json:"source_review_required"`
	SourceReviewID         string   `json:"source_review_id,omitempty"`
	Readiness              string   `json:"readiness"`
	BlockedReason          string   `json:"blocked_reason,omitempty"`
}

// DeliveryUnitLink exposes a real confirmed external reference (such as a
// published branch or PR URL/ID). Links are never fabricated before a real
// target confirms delivery or an owner confirms reconciliation.
type DeliveryUnitLink struct {
	Action            DeliveryAction `json:"action"`
	ExternalRef       string         `json:"external_ref"`
	DeliveryID        string         `json:"delivery_id"`
	BaseRevision      string         `json:"base_revision"`
	AssembledRevision string         `json:"assembled_revision"`
}

// DeliveryUnitDelivery is the durable outcome record of one external delivery
// action attempted for a DeliveryUnit.
type DeliveryUnitDelivery struct {
	Seq                  int64                          `json:"seq"`
	ID                   string                         `json:"id"`
	GroupID              string                         `json:"group_id"`
	UnitID               string                         `json:"unit_id"`
	UnitKey              string                         `json:"unit_key"`
	ProjectID            string                         `json:"project_id"`
	Action               DeliveryAction                 `json:"action"`
	TargetBranch         string                         `json:"target_branch"`
	DeliveryBranch       string                         `json:"delivery_branch"`
	BaseRevision         string                         `json:"base_revision"`
	AssembledRevision    string                         `json:"assembled_revision"`
	State                string                         `json:"state"`
	Version              int64                          `json:"version"`
	AttemptCount         int                            `json:"attempt_count"`
	ActiveAttemptID      string                         `json:"active_attempt_id,omitempty"`
	ProjectPolicyVersion int64                          `json:"project_policy_version"`
	ExternalRef          string                         `json:"external_ref,omitempty"`
	OutcomeSummary       string                         `json:"outcome_summary,omitempty"`
	UnknownReason        string                         `json:"unknown_reason,omitempty"`
	FailureReason        string                         `json:"failure_reason,omitempty"`
	Resolution           string                         `json:"resolution,omitempty"`
	ResolutionReason     string                         `json:"resolution_reason,omitempty"`
	CreatedAt            string                         `json:"created_at"`
	UpdatedAt            string                         `json:"updated_at"`
	FinishedAt           *string                        `json:"finished_at"`
	ResolvedAt           *string                        `json:"resolved_at"`
	Recovery             *RevisionDeliveryRecoveryGuide `json:"recovery,omitempty"`
}

// DeliveryUnitDeliveryAttempt records one discrete target invocation for a
// DeliveryUnitDelivery.
type DeliveryUnitDeliveryAttempt struct {
	ID            string  `json:"id"`
	DeliveryID    string  `json:"delivery_id"`
	AttemptNumber int     `json:"attempt_number"`
	State         string  `json:"state"`
	ExternalRef   string  `json:"external_ref,omitempty"`
	FailureReason string  `json:"failure_reason,omitempty"`
	UnknownReason string  `json:"unknown_reason,omitempty"`
	StartedAt     string  `json:"started_at"`
	FinishedAt    *string `json:"finished_at"`
	Resolution    string  `json:"resolution,omitempty"`
	ResolvedAt    *string `json:"resolved_at"`
}

// BuildDeliveryUnitRecoveryGuide constructs reconciliation steps when a unit
// delivery is in_progress or unknown without permitting blind retries.
func BuildDeliveryUnitRecoveryGuide(d DeliveryUnitDelivery) *RevisionDeliveryRecoveryGuide {
	if d.State == RevisionDeliveryStateInProgress {
		return &RevisionDeliveryRecoveryGuide{
			State:          d.State,
			Action:         string(d.Action),
			VerifyRevision: d.AssembledRevision,
			VerifyBranch:   d.DeliveryBranch,
			Steps: []string{
				"A delivery unit attempt is currently in_progress; do not repeat this delivery action.",
				"Wait for the active attempt to complete, or wait for daemon restart recovery to transition an interrupted in_progress record to unknown.",
				"Owner reconciliation is only permitted once the delivery unit outcome is unknown.",
			},
		}
	}
	if d.State != RevisionDeliveryStateUnknown {
		return nil
	}
	return &RevisionDeliveryRecoveryGuide{
		State:          d.State,
		UnknownReason:  d.UnknownReason,
		Action:         string(d.Action),
		VerifyRevision: d.AssembledRevision,
		VerifyBranch:   d.DeliveryBranch,
		Steps: []string{
			"Do not repeat this unit delivery action automatically while outcome is uncertain.",
			"Inspect the target system for action " + string(d.Action) + " matching branch " + d.DeliveryBranch + ", target branch " + d.TargetBranch + ", base revision " + d.BaseRevision + ", and assembled revision " + d.AssembledRevision + ".",
			"If the target already reflects this exact assembled revision, reconcile delivery " + d.ID + " with confirm_succeeded and optional external_ref.",
			"If you confirmed nothing was applied externally, reconcile delivery " + d.ID + " with confirm_not_applied before any new attempt.",
		},
	}
}

// DeliveryUnit represents one planned/assembled PR unit within a DeliveryGroup.
type DeliveryUnit struct {
	ID                string   `json:"id"`
	GroupID           string   `json:"group_id"`
	ProjectID         string   `json:"project_id"`
	UnitKey           string   `json:"unit_key"`
	MergeOrder        int      `json:"merge_order"`
	DependsOnUnits    []string `json:"depends_on_units"`
	TargetBranch      string   `json:"target_branch"`
	DeliveryBranch    string   `json:"delivery_branch,omitempty"`
	BaseRevision      string   `json:"base_revision,omitempty"`
	AssembledRevision string   `json:"assembled_revision,omitempty"`
	AssemblyState     string   `json:"assembly_state"`
	AssemblyKind      string   `json:"assembly_kind,omitempty"`
	HadConflict       bool     `json:"had_conflict"`
	ConflictSummary   string   `json:"conflict_summary,omitempty"`
	BaseChanged       bool     `json:"base_changed"`
	Version           int64    `json:"version"`
	CreatedAt         string   `json:"created_at"`
	UpdatedAt         string   `json:"updated_at"`
}

// DeliveryUnitGitStatus reports read-only live Git state for one delivery unit.
type DeliveryUnitGitStatus struct {
	LiveTargetHead        string `json:"live_target_head,omitempty"`
	LiveDeliveryHead      string `json:"live_delivery_head,omitempty"`
	DeliveryBranchExists  bool   `json:"delivery_branch_exists"`
	DeliveryBranchMatches bool   `json:"delivery_branch_matches"`
	BaseDrifted           bool   `json:"base_drifted"`
	NeedsReassembly       bool   `json:"needs_reassembly"`
	Error                 string `json:"error,omitempty"`
}

// DeliveryGroupGitStatus reports read-only live Git state for a delivery group.
type DeliveryGroupGitStatus struct {
	TargetBranch   string `json:"target_branch"`
	LiveTargetHead string `json:"live_target_head,omitempty"`
	Healthy        bool   `json:"healthy"`
	Error          string `json:"error,omitempty"`
}

// DeliveryUnitDetail combines a durable DeliveryUnit with its members, live
// readiness, exact verification evaluation, live permission intersection,
// durable delivery outcomes, attempts, real confirmed links, and optional live
// Git drift status.
type DeliveryUnitDetail struct {
	Unit            DeliveryUnit                       `json:"unit"`
	Members         []DeliveryUnitMember               `json:"members"`
	ReviewRequired  bool                               `json:"review_required"`
	ReadinessState  string                             `json:"readiness_state"`
	BlockingReasons []string                           `json:"blocking_reasons"`
	Verification    DeliveryUnitVerificationEvaluation `json:"verification"`
	Verifications   []DeliveryUnitVerification         `json:"verifications"`
	Permissions     EffectiveDeliveryGroupPermissions  `json:"permissions"`
	Deliveries      []DeliveryUnitDelivery             `json:"deliveries"`
	Links           []DeliveryUnitLink                 `json:"links"`
	Git             *DeliveryUnitGitStatus             `json:"git,omitempty"`
}

// DeliveryGroupDetail is the full live diagnostic and operational view of a
// delivery group.
type DeliveryGroupDetail struct {
	Group           DeliveryGroup                     `json:"group"`
	Status          string                            `json:"status"`
	GroupingPolicy  ProjectDeliveryGroupingPolicy     `json:"grouping_policy"`
	ModeAllowedNow  bool                              `json:"mode_allowed_now"`
	Permissions     EffectiveDeliveryGroupPermissions `json:"permissions"`
	Members         []DeliveryGroupMemberStatus       `json:"members"`
	Units           []DeliveryUnitDetail              `json:"units"`
	BlockingReasons []string                          `json:"blocking_reasons"`
	Git             *DeliveryGroupGitStatus           `json:"git,omitempty"`
}

type deliveryGroupStatusCounts struct {
	hasUnknown     bool
	hasDelivering  bool
	hasReadyOrDone bool
	hasBlocked     bool
	hasWaiting     bool
	deliveredCount int
}

// ComputeDeliveryGroupStatus rolls up group status and blocking reasons from
// decision state, live project grouping policy, unit readiness, and delivery
// states. When modeAllowed is false, non-terminal delivery readiness (including
// ready, partial_ready, waiting, and awaiting_decision) is reported as blocked,
// while unknown, in-progress (delivering), and fully confirmed (completed)
// delivery outcomes remain visible.
func ComputeDeliveryGroupStatus(group DeliveryGroup, modeAllowed bool, units []DeliveryUnitDetail) (string, []string) {
	blocking := []string{}
	if !modeAllowed {
		blocking = append(blocking, "group mode is currently disallowed by project grouping policy")
	}
	if group.DecisionState == DeliveryGroupDecisionAwaiting {
		blocking = append(blocking, "awaiting explicit grouping decision with explanation for auto mode")
		if !modeAllowed {
			return DeliveryGroupStatusBlocked, blocking
		}
		return DeliveryGroupStatusAwaitingDecision, blocking
	}
	if len(units) == 0 {
		if !modeAllowed {
			return DeliveryGroupStatusBlocked, blocking
		}
		return DeliveryGroupStatusWaiting, blocking
	}

	c, unitBlocking := rollupDeliveryUnitStates(units)
	blocking = append(blocking, unitBlocking...)
	switch {
	case c.hasUnknown:
		return DeliveryGroupStatusUnknown, blocking
	case c.hasDelivering:
		return DeliveryGroupStatusDelivering, blocking
	case c.deliveredCount == len(units):
		return DeliveryGroupStatusCompleted, blocking
	case !modeAllowed:
		return DeliveryGroupStatusBlocked, blocking
	case c.hasReadyOrDone && (c.hasBlocked || c.hasWaiting):
		return DeliveryGroupStatusPartialReady, blocking
	case c.hasBlocked:
		return DeliveryGroupStatusBlocked, blocking
	case c.hasWaiting:
		return DeliveryGroupStatusWaiting, blocking
	default:
		return DeliveryGroupStatusReady, blocking
	}
}

func rollupDeliveryUnitStates(units []DeliveryUnitDetail) (deliveryGroupStatusCounts, []string) {
	var c deliveryGroupStatusCounts
	blocking := []string{}
	for _, u := range units {
		blocking = append(blocking, u.BlockingReasons...)
		unitDelivered := classifyDeliveryUnitDeliveries(&c, u.Deliveries)
		if unitDelivered {
			c.deliveredCount++
			c.hasReadyOrDone = true
			continue
		}
		switch u.ReadinessState {
		case DeliveryUnitReadinessReady, DeliveryUnitReadinessReadyToAssemble:
			c.hasReadyOrDone = true
		case DeliveryUnitReadinessBlockedMember,
			DeliveryUnitReadinessBlockedDependency,
			DeliveryUnitReadinessConflict,
			DeliveryUnitReadinessGitDrift:
			c.hasBlocked = true
		default:
			c.hasWaiting = true
		}
	}
	return c, blocking
}

// DeliveryGroupDecisionPacketMember carries read-only, secret-free evidence
// for one member request so an isolated agent can evaluate coupling,
// independence, rollbackability, and dependencies without credentials.
type DeliveryGroupDecisionPacketMember struct {
	RequestID        string   `json:"request_id"`
	RequestState     string   `json:"request_state"`
	Readiness        string   `json:"readiness"`
	BlockedReason    string   `json:"blocked_reason,omitempty"`
	DependsOn        []string `json:"depends_on"`
	BaseRevision     string   `json:"base_revision,omitempty"`
	VerifiedRevision string   `json:"verified_revision,omitempty"`
	Branch           string   `json:"branch,omitempty"`
	ReviewRequired   bool     `json:"review_required"`
	ReviewSatisfied  bool     `json:"review_satisfied"`
	ChangedFiles     []string `json:"changed_files"`
}

// DeliveryGroupFileOverlap identifies a repository path modified by two or more
// ready member requests in the same delivery group.
type DeliveryGroupFileOverlap struct {
	Path       string   `json:"path"`
	RequestIDs []string `json:"request_ids"`
}

// DeliveryGroupDecisionPacket is a self-contained, credential-free task packet
// exported by the owner for an isolated agent to decide an auto-mode grouping
// strategy within live project rules.
type DeliveryGroupDecisionPacket struct {
	SchemaVersion    string                              `json:"schema_version"`
	PacketDigest     string                              `json:"packet_digest"`
	GroupID          string                              `json:"group_id"`
	GroupVersion     int64                               `json:"group_version"`
	ProjectID        string                              `json:"project_id"`
	SelectionKind    DeliveryGroupSelectionKind          `json:"selection_kind"`
	GoalID           string                              `json:"goal_id,omitempty"`
	Goal             string                              `json:"goal,omitempty"`
	TargetBranch     string                              `json:"target_branch"`
	LiveTargetHead   string                              `json:"live_target_head"`
	GroupingPolicy   ProjectDeliveryGroupingPolicy       `json:"grouping_policy"`
	Permissions      EffectiveDeliveryGroupPermissions   `json:"permissions"`
	Members          []DeliveryGroupDecisionPacketMember `json:"members"`
	OverlappingFiles []DeliveryGroupFileOverlap          `json:"overlapping_files"`
}

// DeliveryGroupDecisionResponse is the structured decision produced by an
// isolated agent from a DeliveryGroupDecisionPacket and imported by the owner.
type DeliveryGroupDecisionResponse struct {
	SchemaVersion         string                      `json:"schema_version"`
	GroupID               string                      `json:"group_id"`
	GroupVersion          int64                       `json:"group_version"`
	GroupingPolicyVersion int64                       `json:"grouping_policy_version"`
	PacketDigest          string                      `json:"packet_digest"`
	AgentLabel            string                      `json:"agent_label"`
	Strategy              DeliveryGroupingStrategy    `json:"strategy"`
	Explanation           string                      `json:"explanation"`
	Units                 []DeliveryUnitPartitionSpec `json:"units,omitempty"`
}

// ComputeDeliveryGroupDecisionPacketDigest returns the deterministic SHA-256
// hex digest binding an agent decision response to the exact group version,
// project grouping policy, live effective permissions, target head, members,
// revisions, and changed files.
func ComputeDeliveryGroupDecisionPacketDigest(p DeliveryGroupDecisionPacket) string {
	binding := struct {
		SchemaVersion         string                              `json:"schema_version"`
		GroupID               string                              `json:"group_id"`
		GroupVersion          int64                               `json:"group_version"`
		ProjectID             string                              `json:"project_id"`
		SelectionKind         DeliveryGroupSelectionKind          `json:"selection_kind"`
		GoalID                string                              `json:"goal_id,omitempty"`
		TargetBranch          string                              `json:"target_branch"`
		LiveTargetHead        string                              `json:"live_target_head"`
		GroupingPolicyVersion int64                               `json:"grouping_policy_version"`
		DefaultMode           DeliveryGroupingMode                `json:"default_mode"`
		AllowedModes          []DeliveryGroupingMode              `json:"allowed_modes"`
		Permissions           EffectiveDeliveryGroupPermissions   `json:"permissions"`
		Members               []DeliveryGroupDecisionPacketMember `json:"members"`
		OverlappingFiles      []DeliveryGroupFileOverlap          `json:"overlapping_files"`
	}{
		SchemaVersion:         p.SchemaVersion,
		GroupID:               p.GroupID,
		GroupVersion:          p.GroupVersion,
		ProjectID:             p.ProjectID,
		SelectionKind:         p.SelectionKind,
		GoalID:                p.GoalID,
		TargetBranch:          p.TargetBranch,
		LiveTargetHead:        p.LiveTargetHead,
		GroupingPolicyVersion: p.GroupingPolicy.Version,
		DefaultMode:           p.GroupingPolicy.DefaultMode,
		AllowedModes:          p.GroupingPolicy.AllowedModes,
		Permissions:           p.Permissions,
		Members:               p.Members,
		OverlappingFiles:      p.OverlappingFiles,
	}
	raw, _ := json.Marshal(binding)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func classifyDeliveryUnitDeliveries(c *deliveryGroupStatusCounts, deliveries []DeliveryUnitDelivery) bool {
	delivered := false
	for _, d := range deliveries {
		switch d.State {
		case RevisionDeliveryStateUnknown:
			c.hasUnknown = true
		case RevisionDeliveryStateInProgress:
			c.hasDelivering = true
		case RevisionDeliveryStateSucceeded:
			delivered = true
		}
	}
	return delivered
}
