package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
	"uuid"
)

const (
	WaveMaxTitleRunes       = 200
	WaveMaxProjects         = 32
	WaveMaxItems            = 64
	WaveMaxGoalBytes        = 16 * 1024
	WaveMaxCommentBytes     = 4096
	WaveMaxMergeConditions  = 16
	WaveMaxMergeRevisions   = 32
	WaveMaxBranchNameBytes  = 255
	WaveKeyMaxBytes         = 64
	WaveDigestHexLen        = 64
	WaveEventCreated        = "wave.created"
	WaveEventVersionCreated = "wave.version.created"
	WaveEventDecided        = "wave.decision.recorded"
)

// WaveProjectKind classifies how a wave version references a local project.
type WaveProjectKind string

const (
	WaveProjectExisting       WaveProjectKind = "existing"
	WaveProjectAttachExisting WaveProjectKind = "attach_existing"
	WaveProjectAttachNew      WaveProjectKind = "attach_new"
)

// WavePreviewStatus reports whether an evaluated project or work item is ready
// for admission or blocked with explicit sanitized reasons.
type WavePreviewStatus string

const (
	WavePreviewReady   WavePreviewStatus = "ready"
	WavePreviewBlocked WavePreviewStatus = "blocked"
)

// WaveItemReapprovalState compares an evaluated item against the latest
// owner-approved wave version so revisions re-approve only affected items.
type WaveItemReapprovalState string

const (
	WaveReapprovalNew       WaveItemReapprovalState = "new"
	WaveReapprovalUnchanged WaveItemReapprovalState = "unchanged"
	WaveReapprovalChanged   WaveItemReapprovalState = "changed"
	WaveReapprovalBlocked   WaveItemReapprovalState = "blocked"
)

// WaveDecisionKind is the owner's explicit decision on one exact wave version.
type WaveDecisionKind string

const (
	WaveDecisionApproved  WaveDecisionKind = "approved"
	WaveDecisionRejected  WaveDecisionKind = "rejected"
	WaveDecisionCancelled WaveDecisionKind = "cancelled"
)

// WaveAuthorizationScope records what one owner approval authorizes for an item.
type WaveAuthorizationScope string

const (
	WaveAuthAdmit          WaveAuthorizationScope = "admit"
	WaveAuthKeepExisting   WaveAuthorizationScope = "keep_existing"
	WaveAuthBlockedSkipped WaveAuthorizationScope = "blocked_skipped"
)

// WaveAttachmentAction records what one owner approval authorizes for a project.
type WaveAttachmentAction string

const (
	WaveAttachExistingProject WaveAttachmentAction = "existing"
	WaveAttachBindExisting    WaveAttachmentAction = "attach_existing"
	WaveAttachCreateNew       WaveAttachmentAction = "attach_new"
	WaveAttachKeepExisting    WaveAttachmentAction = "keep_existing"
	WaveAttachBlockedSkipped  WaveAttachmentAction = "blocked_skipped"
)

// ValidWaveKey reports whether key is a safe stable wave project or item key
// (1..64 ASCII bytes, alnum start, only [a-zA-Z0-9._-], no "..").
func ValidWaveKey(key string) bool {
	if len(key) == 0 || len(key) > WaveKeyMaxBytes || strings.Contains(key, "..") {
		return false
	}
	if !isProfileASCIIAlphaNum(key[0]) {
		return false
	}
	for i := range len(key) {
		b := key[i]
		if !isProfileASCIIAlphaNum(b) && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

// ValidWaveDecision reports whether kind is a supported owner wave decision.
func ValidWaveDecision(kind WaveDecisionKind) bool {
	switch kind {
	case WaveDecisionApproved, WaveDecisionRejected, WaveDecisionCancelled:
		return true
	default:
		return false
	}
}

// ValidWaveDigest reports whether digest is a 64-character lowercase hex SHA-256.
func ValidWaveDigest(digest string) bool {
	return ValidProfileVersion(digest)
}

// ValidWaveBranchName validates a Git target branch name for merge conditions
// without consulting Git on disk.
func ValidWaveBranchName(name string) bool {
	if len(name) == 0 || len(name) > WaveMaxBranchNameBytes || !utf8.ValidString(name) {
		return false
	}
	if name == "@" || name == "HEAD" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") {
		return false
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") || strings.HasSuffix(name, ".lock") {
		return false
	}
	return !hasInvalidBranchRune(name) && validBranchSegments(name)
}

func hasInvalidBranchRune(name string) bool {
	for _, r := range name {
		if r <= 0x20 || r == 0x7f {
			return true
		}
		switch r {
		case '~', '^', ':', '?', '*', '[', '\\':
			return true
		}
	}
	return false
}

func validBranchSegments(name string) bool {
	for seg := range strings.SplitSeq(name, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
}

// ValidateWaveActor enforces that only the local owner may author or decide waves.
func ValidateWaveActor(actor string) error {
	if actor != RequestOwner {
		return &Error{Code: "forbidden", Message: "only owner may create, revise, or decide waves"}
	}
	return nil
}

// CheckWaveVersion validates optimistic concurrency on wave versions.
func CheckWaveVersion(expected, actual int64) error {
	if expected < 1 {
		return Invalid("positive expected_version required")
	}
	if expected != actual {
		return &Error{
			Code:              "conflict",
			Message:           "wave version conflict",
			CurrentVersion:    actual,
			HasCurrentVersion: true,
		}
	}
	return nil
}

// WaveBlocker is a sanitized, path/secret-free reason why a wave project or
// work item cannot be admitted.
type WaveBlocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// WaveProfileSet pins only privacy-safe trusted catalog profile references
// (name + 64-hex version). Commands, executable paths, private HOMEs, and
// secrets are never stored or returned.
type WaveProfileSet struct {
	Coordinator    *ProfileRef `json:"coordinator,omitempty"`
	Developer      *ProfileRef `json:"developer,omitempty"`
	Review         *ProfileRef `json:"review,omitempty"`
	Research       *ProfileRef `json:"research,omitempty"`
	DeliveryChecks *ProfileRef `json:"delivery_checks,omitempty"`
}

// WaveRoleVersions pins canonical 64-hex SHA-256 content versions for
// statically configured inline roles that have no named catalog ProfileRef.
// Commands, executable paths, private HOMEs, models, and secrets are never
// stored or returned.
type WaveRoleVersions struct {
	Coordinator    string `json:"coordinator,omitempty"`
	Developer      string `json:"developer,omitempty"`
	Review         string `json:"review,omitempty"`
	Research       string `json:"research,omitempty"`
	DeliveryChecks string `json:"delivery_checks,omitempty"`
}

// ValidWaveRoleVersions reports whether every non-empty role version in v is a
// valid 64-character lowercase hex SHA-256 digest.
func ValidWaveRoleVersions(v *WaveRoleVersions) bool {
	if v == nil {
		return true
	}
	for _, digest := range []string{v.Coordinator, v.Developer, v.Review, v.Research, v.DeliveryChecks} {
		if digest != "" && !ValidProfileVersion(digest) {
			return false
		}
	}
	return true
}

// WaveProjectSpec is the authoritative, server-evaluated state of one project
// referenced by a wave version.
type WaveProjectSpec struct {
	Key                   string              `json:"key"`
	Kind                  WaveProjectKind     `json:"kind"`
	ProjectID             string              `json:"project_id,omitempty"`
	Name                  string              `json:"name"`
	Description           string              `json:"description,omitempty"`
	RootPath              string              `json:"root_path"`
	RepoCommonDir         string              `json:"repo_common_dir,omitempty"`
	ObjectFormat          string              `json:"object_format,omitempty"`
	ObservedHead          string              `json:"observed_head,omitempty"`
	ReviewMode            ReviewMode          `json:"review_mode"`
	ReviewRequired        bool                `json:"review_required"`
	BindingSource         string              `json:"binding_source"`
	MaxConcurrentRequests int                 `json:"max_concurrent_requests"`
	SharedRepoGroupLimit  int                 `json:"shared_repo_group_limit"`
	Profiles              WaveProfileSet      `json:"profiles"`
	InlineRoleVersions    *WaveRoleVersions   `json:"inline_role_versions,omitempty"`
	ConfigFingerprint     string              `json:"config_fingerprint,omitempty"`
	DeliveryScope         string              `json:"delivery_scope"`
	DeliveryPermissions   DeliveryPermissions `json:"delivery_permissions"`
	Status                WavePreviewStatus   `json:"status"`
	Blockers              []WaveBlocker       `json:"blockers"`
	ConditionDigest       string              `json:"condition_digest"`
}

// WaveMergeCondition declares a read-only "merge first" precondition against a
// target branch and expected revisions or sibling wave items. It never grants
// merge or push permissions.
type WaveMergeCondition struct {
	TargetBranch      string   `json:"target_branch"`
	RequiredRevisions []string `json:"required_revisions,omitempty"`
	RequiredItemKeys  []string `json:"required_item_keys,omitempty"`
	GrantsMergeOrPush bool     `json:"grants_merge_or_push"`
}

// WavePermissionSummary explicitly states the authoritative permissions for a
// wave work item. Caller input can never elevate these permissions.
type WavePermissionSummary struct {
	DeliveryScope       string              `json:"delivery_scope"`
	Delivery            DeliveryPermissions `json:"delivery"`
	AllowsProjectAttach bool                `json:"allows_project_attach"`
	AllowsMerge         bool                `json:"allows_merge"`
	AllowsPush          bool                `json:"allows_push"`
}

// WaveLimitSummary reports the effective concurrency limits for a wave item.
type WaveLimitSummary struct {
	ProjectMaxConcurrent    int    `json:"project_max_concurrent"`
	SharedRepoMaxConcurrent int    `json:"shared_repo_max_concurrent"`
	RepoCommonDir           string `json:"repo_common_dir,omitempty"`
}

// WaveWorkItem is one planned work unit in an immutable wave version. Its Key
// is stable across versions so revisions can re-approve only changed items.
type WaveWorkItem struct {
	Key                  string                  `json:"key"`
	ProjectKey           string                  `json:"project_key"`
	Goal                 string                  `json:"goal"`
	EpicKey              string                  `json:"epic_key,omitempty"`
	ExpectedBaseRevision string                  `json:"expected_base_revision,omitempty"`
	ReviewRequired       bool                    `json:"review_required"`
	DependsOn            []string                `json:"depends_on"`
	MergeConditions      []WaveMergeCondition    `json:"merge_conditions"`
	Permissions          WavePermissionSummary   `json:"permissions"`
	Limits               WaveLimitSummary        `json:"limits"`
	Status               WavePreviewStatus       `json:"status"`
	Blockers             []WaveBlocker           `json:"blockers"`
	ReapprovalState      WaveItemReapprovalState `json:"reapproval_state"`
	ConditionDigest      string                  `json:"condition_digest"`
}

// WaveVersionDiff summarizes structural and condition changes relative to the
// immediately preceding wave version (FromVersion). Selective item re-approval
// (WaveWorkItem.ReapprovalState and item reapproval counters) is always
// computed separately against the latest owner-approved decision.
type WaveVersionDiff struct {
	FromVersion     int64    `json:"from_version"`
	AddedProjects   []string `json:"added_projects"`
	ChangedProjects []string `json:"changed_projects"`
	RemovedProjects []string `json:"removed_projects"`
	AddedItems      []string `json:"added_items"`
	ChangedItems    []string `json:"changed_items"`
	UnchangedItems  []string `json:"unchanged_items"`
	RemovedItems    []string `json:"removed_items"`
	BlockedItems    []string `json:"blocked_items"`
}

// WaveVersion is one immutable, server-evaluated wave preview/snapshot.
// Owner decisions cryptographically bind to its exact Version and Digest.
type WaveVersion struct {
	WaveID             string            `json:"wave_id,omitempty"`
	Version            int64             `json:"version"`
	Digest             string            `json:"digest"`
	Title              string            `json:"title"`
	EpicKey            string            `json:"epic_key,omitempty"`
	Projects           []WaveProjectSpec `json:"projects"`
	Items              []WaveWorkItem    `json:"items"`
	ReadyProjects      int               `json:"ready_projects"`
	BlockedProjects    int               `json:"blocked_projects"`
	PendingAttachments int               `json:"pending_attachments"`
	ReadyItems         int               `json:"ready_items"`
	BlockedItems       int               `json:"blocked_items"`
	UnchangedItems     int               `json:"unchanged_items"`
	ChangedItems       int               `json:"changed_items"`
	NewItems           int               `json:"new_items"`
	Diff               *WaveVersionDiff  `json:"diff,omitempty"`
	CreatedBy          string            `json:"created_by"`
	CreatedAt          string            `json:"created_at"`
}

// WaveAuthorizedAttachment binds an owner approval to one exact project
// attachment specification (or records it as existing/kept/blocked).
type WaveAuthorizedAttachment struct {
	ProjectKey            string               `json:"project_key"`
	Kind                  WaveProjectKind      `json:"kind"`
	Action                WaveAttachmentAction `json:"action"`
	CarryOverFromVersion  int64                `json:"carry_over_from_version,omitempty"`
	ProjectID             string               `json:"project_id,omitempty"`
	Name                  string               `json:"name"`
	Description           string               `json:"description,omitempty"`
	CanonicalRoot         string               `json:"canonical_root"`
	RepoCommonDir         string               `json:"repo_common_dir,omitempty"`
	ObjectFormat          string               `json:"object_format,omitempty"`
	ObservedHead          string               `json:"observed_head,omitempty"`
	ReviewMode            ReviewMode           `json:"review_mode"`
	MaxConcurrentRequests int                  `json:"max_concurrent_requests"`
	Profiles              WaveProfileSet       `json:"profiles"`
	InlineRoleVersions    *WaveRoleVersions    `json:"inline_role_versions,omitempty"`
	ConfigFingerprint     string               `json:"config_fingerprint,omitempty"`
	ConditionDigest       string               `json:"condition_digest"`
}

// WaveAuthorizedItem binds an owner approval to one exact work item and its
// evaluated conditions.
type WaveAuthorizedItem struct {
	ItemKey              string                 `json:"item_key"`
	ProjectKey           string                 `json:"project_key"`
	Scope                WaveAuthorizationScope `json:"scope"`
	CarryOverFromVersion int64                  `json:"carry_over_from_version,omitempty"`
	ConditionDigest      string                 `json:"condition_digest"`
}

// WaveDecision is the durable, immutable owner decision binding one exact wave
// version and digest to authorized project attachments and work items.
type WaveDecision struct {
	ID                    string                     `json:"id"`
	WaveID                string                     `json:"wave_id"`
	WaveVersion           int64                      `json:"wave_version"`
	VersionDigest         string                     `json:"version_digest"`
	Decision              WaveDecisionKind           `json:"decision"`
	Actor                 string                     `json:"actor"`
	Comment               string                     `json:"comment,omitempty"`
	AuthorizedAttachments []WaveAuthorizedAttachment `json:"authorized_attachments"`
	AuthorizedItems       []WaveAuthorizedItem       `json:"authorized_items"`
	CreatedAt             string                     `json:"created_at"`
}

// WaveEvent is an immutable audit record emitted atomically with wave creation,
// revision, and owner decision commits.
type WaveEvent struct {
	Seq         int64          `json:"seq"`
	WaveID      string         `json:"wave_id"`
	WaveVersion int64          `json:"wave_version"`
	DecisionID  string         `json:"decision_id,omitempty"`
	Action      string         `json:"action"`
	Actor       string         `json:"actor"`
	Timestamp   string         `json:"timestamp"`
	Detail      map[string]any `json:"detail"`
}

// Wave is the top-level summary record for a cross-project versioned wave.
type Wave struct {
	ID                    string           `json:"id"`
	Title                 string           `json:"title"`
	EpicKey               string           `json:"epic_key,omitempty"`
	CurrentVersion        int64            `json:"current_version"`
	LatestDecisionID      string           `json:"latest_decision_id,omitempty"`
	LatestDecisionVersion int64            `json:"latest_decision_version,omitempty"`
	LatestDecisionKind    WaveDecisionKind `json:"latest_decision_kind,omitempty"`
	CreatedBy             string           `json:"created_by"`
	CreatedAt             string           `json:"created_at"`
	UpdatedAt             string           `json:"updated_at"`
}

// WaveCreateReceipt is the durable mutation receipt returned by POST /v1/waves.
type WaveCreateReceipt struct {
	Wave    Wave        `json:"wave"`
	Version WaveVersion `json:"version"`
}

// WaveView pairs the wave summary and authoritative current version with
// bounded, paginated slices of immutable version, decision, and event history.
type WaveView struct {
	Wave               Wave           `json:"wave"`
	CurrentVersion     WaveVersion    `json:"current_version"`
	Versions           []WaveVersion  `json:"versions"`
	Decisions          []WaveDecision `json:"decisions"`
	Events             []WaveEvent    `json:"events"`
	NextVersionsAfter  int64          `json:"next_versions_after"`
	HasMoreVersions    bool           `json:"has_more_versions"`
	NextDecisionsAfter int64          `json:"next_decisions_after"`
	HasMoreDecisions   bool           `json:"has_more_decisions"`
	NextEventsAfter    int64          `json:"next_events_after"`
	HasMoreEvents      bool           `json:"has_more_events"`
}

// ComputeWaveProjectConditionDigest returns a deterministic 64-hex SHA-256
// digest of all evaluated conditions for one project in a wave version.
func ComputeWaveProjectConditionDigest(p WaveProjectSpec) string {
	canonical := struct {
		Key                   string              `json:"key"`
		Kind                  WaveProjectKind     `json:"kind"`
		ProjectID             string              `json:"project_id,omitempty"`
		Name                  string              `json:"name"`
		Description           string              `json:"description,omitempty"`
		RootPath              string              `json:"root_path"`
		RepoCommonDir         string              `json:"repo_common_dir,omitempty"`
		ObjectFormat          string              `json:"object_format,omitempty"`
		ObservedHead          string              `json:"observed_head,omitempty"`
		ReviewMode            ReviewMode          `json:"review_mode"`
		ReviewRequired        bool                `json:"review_required"`
		BindingSource         string              `json:"binding_source"`
		MaxConcurrentRequests int                 `json:"max_concurrent_requests"`
		SharedRepoGroupLimit  int                 `json:"shared_repo_group_limit"`
		Profiles              WaveProfileSet      `json:"profiles"`
		InlineRoleVersions    *WaveRoleVersions   `json:"inline_role_versions,omitempty"`
		ConfigFingerprint     string              `json:"config_fingerprint,omitempty"`
		DeliveryScope         string              `json:"delivery_scope"`
		DeliveryPermissions   DeliveryPermissions `json:"delivery_permissions"`
		Status                WavePreviewStatus   `json:"status"`
		Blockers              []WaveBlocker       `json:"blockers"`
	}{
		Key:                   p.Key,
		Kind:                  p.Kind,
		ProjectID:             p.ProjectID,
		Name:                  p.Name,
		Description:           p.Description,
		RootPath:              p.RootPath,
		RepoCommonDir:         p.RepoCommonDir,
		ObjectFormat:          p.ObjectFormat,
		ObservedHead:          p.ObservedHead,
		ReviewMode:            p.ReviewMode,
		ReviewRequired:        p.ReviewRequired,
		BindingSource:         p.BindingSource,
		MaxConcurrentRequests: p.MaxConcurrentRequests,
		SharedRepoGroupLimit:  p.SharedRepoGroupLimit,
		Profiles:              p.Profiles,
		InlineRoleVersions:    p.InlineRoleVersions,
		ConfigFingerprint:     p.ConfigFingerprint,
		DeliveryScope:         p.DeliveryScope,
		DeliveryPermissions:   p.DeliveryPermissions,
		Status:                p.Status,
		Blockers:              p.Blockers,
	}
	return waveTaggedDigest("artel.wave.project.v1\x00", canonical)
}

type wavePrereqDigest struct {
	Key             string `json:"key"`
	ConditionDigest string `json:"condition_digest"`
}

type canonicalWaveMergeCondition struct {
	TargetBranch        string             `json:"target_branch"`
	RequiredRevisions   []string           `json:"required_revisions,omitempty"`
	RequiredItemKeys    []string           `json:"required_item_keys,omitempty"`
	RequiredItemDigests []wavePrereqDigest `json:"required_item_digests,omitempty"`
	GrantsMergeOrPush   bool               `json:"grants_merge_or_push"`
}

// ComputeWaveItemConditionDigest returns a deterministic 64-hex SHA-256 digest
// of all evaluated conditions for one work item in a wave version, including
// the evaluated condition digests of all prerequisite items in depends_on and
// merge_conditions[].required_item_keys so transitive prerequisite changes
// invalidate dependent approvals.
func ComputeWaveItemConditionDigest(item WaveWorkItem, projectConditionDigest string, prerequisiteDigests ...map[string]string) string {
	prereqs := map[string]string{}
	for _, m := range prerequisiteDigests {
		for k, v := range m {
			prereqs[k] = v
		}
	}
	deps := slices.Clone(item.DependsOn)
	slices.Sort(deps)
	depDigests := make([]wavePrereqDigest, 0, len(deps))
	for _, k := range deps {
		depDigests = append(depDigests, wavePrereqDigest{Key: k, ConditionDigest: prereqs[k]})
	}
	conds := make([]canonicalWaveMergeCondition, len(item.MergeConditions))
	for i, c := range item.MergeConditions {
		revs := slices.Clone(c.RequiredRevisions)
		slices.Sort(revs)
		keys := slices.Clone(c.RequiredItemKeys)
		slices.Sort(keys)
		keyDigests := make([]wavePrereqDigest, 0, len(keys))
		for _, k := range keys {
			keyDigests = append(keyDigests, wavePrereqDigest{Key: k, ConditionDigest: prereqs[k]})
		}
		conds[i] = canonicalWaveMergeCondition{
			TargetBranch:        c.TargetBranch,
			RequiredRevisions:   revs,
			RequiredItemKeys:    keys,
			RequiredItemDigests: keyDigests,
			GrantsMergeOrPush:   false,
		}
	}
	canonical := struct {
		Key                    string                        `json:"key"`
		ProjectKey             string                        `json:"project_key"`
		ProjectConditionDigest string                        `json:"project_condition_digest"`
		Goal                   string                        `json:"goal"`
		EpicKey                string                        `json:"epic_key,omitempty"`
		ExpectedBaseRevision   string                        `json:"expected_base_revision,omitempty"`
		ReviewRequired         bool                          `json:"review_required"`
		DependsOn              []string                      `json:"depends_on"`
		DependsOnDigests       []wavePrereqDigest            `json:"depends_on_digests,omitempty"`
		MergeConditions        []canonicalWaveMergeCondition `json:"merge_conditions"`
		Permissions            WavePermissionSummary         `json:"permissions"`
		Limits                 WaveLimitSummary              `json:"limits"`
		Status                 WavePreviewStatus             `json:"status"`
		Blockers               []WaveBlocker                 `json:"blockers"`
	}{
		Key:                    item.Key,
		ProjectKey:             item.ProjectKey,
		ProjectConditionDigest: projectConditionDigest,
		Goal:                   item.Goal,
		EpicKey:                item.EpicKey,
		ExpectedBaseRevision:   item.ExpectedBaseRevision,
		ReviewRequired:         item.ReviewRequired,
		DependsOn:              deps,
		DependsOnDigests:       depDigests,
		MergeConditions:        conds,
		Permissions:            item.Permissions,
		Limits:                 item.Limits,
		Status:                 item.Status,
		Blockers:               item.Blockers,
	}
	return waveTaggedDigest("artel.wave.item.v1\x00", canonical)
}

// ComputeWaveVersionDigest returns a deterministic 64-hex SHA-256 digest of the
// entire evaluated wave version composition and conditions.
func ComputeWaveVersionDigest(v WaveVersion) string {
	canonical := struct {
		Title    string            `json:"title"`
		EpicKey  string            `json:"epic_key,omitempty"`
		Projects []WaveProjectSpec `json:"projects"`
		Items    []WaveWorkItem    `json:"items"`
	}{
		Title:    v.Title,
		EpicKey:  v.EpicKey,
		Projects: v.Projects,
		Items:    v.Items,
	}
	return waveTaggedDigest("artel.wave.version.v1\x00", canonical)
}

func waveTaggedDigest(tag string, payload any) string {
	data, _ := json.Marshal(payload)
	buf := make([]byte, 0, len(tag)+len(data))
	buf = append(buf, tag...)
	buf = append(buf, data...)
	sum := sha256.Sum256(buf)
	return hex.EncodeToString(sum[:])
}

// ValidateWaveVersionStructural checks structural invariants of an evaluated
// WaveVersion before persisting it to SQLite.
func ValidateWaveVersionStructural(v WaveVersion) error {
	if err := ValidateText(v.Title, 1, WaveMaxTitleRunes); err != nil || strings.ContainsRune(v.Title, 0) {
		return Invalid("wave title must be 1 to 200 valid UTF-8 characters")
	}
	if v.EpicKey != "" && !ValidEpicKey(v.EpicKey) {
		return Invalid("invalid wave epic_key")
	}
	if !ValidWaveDigest(v.Digest) {
		return Invalid("invalid wave version digest")
	}
	projKeys, err := validateWaveVersionProjects(v.Projects)
	if err != nil {
		return err
	}
	return validateWaveVersionItems(v.Items, projKeys)
}

func validateWaveVersionProjects(projects []WaveProjectSpec) (map[string]bool, error) {
	if len(projects) < 1 || len(projects) > WaveMaxProjects {
		return nil, Invalid("wave requires 1 to 32 projects")
	}
	projKeys := make(map[string]bool, len(projects))
	for _, p := range projects {
		if !ValidWaveKey(p.Key) || projKeys[p.Key] {
			return nil, Invalid("invalid or duplicate wave project key")
		}
		projKeys[p.Key] = true
		if p.ProjectID != "" {
			parsed, err := uuid.Parse(p.ProjectID)
			if err != nil || parsed.String() != p.ProjectID {
				return nil, Invalid("invalid project_id in wave project")
			}
		}
		if p.ObservedHead != "" && !ValidGitRevision(p.ObservedHead) {
			return nil, Invalid("invalid observed_head revision in wave project")
		}
		if !ValidWaveRoleVersions(p.InlineRoleVersions) {
			return nil, Invalid("invalid inline_role_versions in wave project")
		}
		if !ValidWaveDigest(p.ConditionDigest) {
			return nil, Invalid("invalid project condition_digest")
		}
	}
	return projKeys, nil
}

func validateWaveVersionItems(items []WaveWorkItem, projKeys map[string]bool) error {
	if len(items) < 1 || len(items) > WaveMaxItems {
		return Invalid("wave requires 1 to 64 work items")
	}
	itemKeys := make(map[string]bool, len(items))
	for _, item := range items {
		if err := validateWaveWorkItem(item, projKeys, itemKeys); err != nil {
			return err
		}
		itemKeys[item.Key] = true
	}
	return validateWaveItemGraph(items, itemKeys)
}

func validateWaveWorkItem(item WaveWorkItem, projKeys, seenKeys map[string]bool) error {
	if !ValidWaveKey(item.Key) || seenKeys[item.Key] {
		return Invalid("invalid or duplicate wave item key")
	}
	if !projKeys[item.ProjectKey] {
		return Invalid("wave item references unknown project_key")
	}
	if !utf8.ValidString(item.Goal) || len(item.Goal) > WaveMaxGoalBytes || strings.ContainsRune(item.Goal, 0) || strings.TrimSpace(item.Goal) == "" {
		return Invalid("invalid wave item goal")
	}
	if item.EpicKey != "" && !ValidEpicKey(item.EpicKey) {
		return Invalid("invalid wave item epic_key")
	}
	if item.ExpectedBaseRevision != "" && !ValidGitRevision(item.ExpectedBaseRevision) {
		return Invalid("invalid wave item expected_base_revision")
	}
	if !ValidWaveDigest(item.ConditionDigest) {
		return Invalid("invalid item condition_digest")
	}
	if len(item.MergeConditions) > WaveMaxMergeConditions {
		return Invalid("too many merge conditions on wave item")
	}
	for _, mc := range item.MergeConditions {
		if err := validateWaveMergeCondition(mc); err != nil {
			return err
		}
	}
	return nil
}

func validateWaveMergeCondition(mc WaveMergeCondition) error {
	if mc.GrantsMergeOrPush {
		return Invalid("merge conditions cannot grant merge or push permissions")
	}
	if !ValidWaveBranchName(mc.TargetBranch) {
		return Invalid("invalid merge condition target_branch")
	}
	if len(mc.RequiredRevisions) > WaveMaxMergeRevisions {
		return Invalid("too many required_revisions on merge condition")
	}
	for _, rev := range mc.RequiredRevisions {
		if !ValidGitRevision(rev) {
			return Invalid("invalid merge condition required_revision")
		}
	}
	return nil
}

func validateWaveItemGraph(items []WaveWorkItem, itemKeys map[string]bool) error {
	adj := make(map[string][]string, len(items))
	for _, item := range items {
		seenDep := make(map[string]bool, len(item.DependsOn))
		for _, dep := range item.DependsOn {
			if dep == item.Key || !itemKeys[dep] || seenDep[dep] {
				return Invalid("invalid wave item depends_on reference")
			}
			seenDep[dep] = true
			adj[item.Key] = append(adj[item.Key], dep)
		}
		for _, mc := range item.MergeConditions {
			seenReq := make(map[string]bool, len(mc.RequiredItemKeys))
			for _, rk := range mc.RequiredItemKeys {
				if rk == item.Key || !itemKeys[rk] || seenReq[rk] {
					return Invalid("invalid merge condition required_item_keys reference")
				}
				seenReq[rk] = true
				adj[item.Key] = append(adj[item.Key], rk)
			}
		}
	}
	if hasWaveDependencyCycle(items, adj) {
		return Invalid("wave item dependency cycle detected")
	}
	return nil
}

func hasWaveDependencyCycle(items []WaveWorkItem, adj map[string][]string) bool {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	state := make(map[string]int, len(items))
	var visit func(string) bool
	visit = func(node string) bool {
		state[node] = visiting
		for _, next := range adj[node] {
			if state[next] == visiting {
				return true
			}
			if state[next] == unvisited && visit(next) {
				return true
			}
		}
		state[node] = visited
		return false
	}
	for _, item := range items {
		if state[item.Key] == unvisited && visit(item.Key) {
			return true
		}
	}
	return false
}
