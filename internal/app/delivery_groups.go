package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// DeliveryUnitUncertainError reports that a delivery unit invocation ended with
// an unknown external outcome and was durably fenced in state=unknown.
type DeliveryUnitUncertainError struct {
	Delivery domain.DeliveryUnitDelivery
	Reason   string
}

func (e *DeliveryUnitUncertainError) Error() string {
	return "delivery unit outcome is unknown (" + e.Reason + "); reconciliation required"
}

// DeliveryUnitTargetRequest carries the verified, policy-approved payload
// passed to an external delivery target for one DeliveryUnit after write-ahead
// persistence and live Git ref verification.
type DeliveryUnitTargetRequest struct {
	DeliveryID          string
	AttemptID           string
	ProjectID           string
	GroupID             string
	UnitID              string
	UnitKey             string
	MergeOrder          int
	DependsOnUnits      []string
	PrerequisiteRefs    map[string]string
	Action              domain.DeliveryAction
	TargetBranch        string
	DeliveryBranch      string
	BaseRevision        string
	AssembledRevision   string
	AssemblyKind        string
	MemberRequestIDs    []string
	Members             []domain.DeliveryUnitMember
	EffectivePolicy     domain.DeliveryPermissions
	GroupGoal           string
	SelectionKind       domain.DeliveryGroupSelectionKind
	ResolvedStrategy    domain.DeliveryGroupingStrategy
	DecisionExplanation string
}

// DeliveryUnitTarget executes one external delivery action for a verified
// DeliveryUnit. Production arteld leaves this nil (local-only pilot); tests
// plug in a test-only recipient to exercise the real decision, Git ref lock,
// persistence, and recovery pipeline.
type DeliveryUnitTarget interface {
	DeliverUnit(ctx context.Context, req DeliveryUnitTargetRequest) (DeliveryTargetReceipt, error)
}

// DeliveryUnitLookupStatus classifies what a read-only target inspection proved
// about an uncertain delivery attempt.
type DeliveryUnitLookupStatus string

const (
	DeliveryUnitLookupConfirmedApplied    DeliveryUnitLookupStatus = "confirmed_applied"
	DeliveryUnitLookupConfirmedNotApplied DeliveryUnitLookupStatus = "confirmed_not_applied"
	DeliveryUnitLookupIndeterminate       DeliveryUnitLookupStatus = "indeterminate"
)

// DeliveryUnitLookupRequest identifies the exact unit delivery to inspect
// read-only during reconciliation after a lost response or daemon restart.
type DeliveryUnitLookupRequest struct {
	DeliveryID        string
	ProjectID         string
	GroupID           string
	UnitID            string
	UnitKey           string
	Action            domain.DeliveryAction
	TargetBranch      string
	DeliveryBranch    string
	BaseRevision      string
	AssembledRevision string
}

// DeliveryUnitLookupResult is the read-only verdict from inspecting a target
// system for an unknown delivery outcome.
type DeliveryUnitLookupResult struct {
	Status      DeliveryUnitLookupStatus
	ExternalRef string
	Reason      string
}

// DeliveryUnitTargetInspector optionally provides read-only external state
// inspection to reconcile unknown unit deliveries without blind retries.
type DeliveryUnitTargetInspector interface {
	InspectUnitDelivery(ctx context.Context, req DeliveryUnitLookupRequest) (DeliveryUnitLookupResult, error)
}

// DeliveryUnitVerifyRequest supplies an isolated detached checkout and exact
// verified revisions to a trusted daemon-configured verifier.
type DeliveryUnitVerifyRequest struct {
	ProjectID         string
	ProjectRoot       string
	GroupID           string
	UnitID            string
	UnitKey           string
	TargetBranch      string
	DeliveryBranch    string
	BaseRevision      string
	AssembledRevision string
	AssemblyKind      string
	Workdir           string
	ReviewRequired    bool
	MemberRequestIDs  []string
}

// DeliveryUnitCheckOutcome is the real verdict produced by a trusted project
// verification runner (never accepted from client-supplied request flags).
type DeliveryUnitCheckOutcome struct {
	Passed  bool
	Summary string
}

// DeliveryUnitReviewOutcome is the real verdict produced by a trusted revmux
// review runner (never accepted from client-supplied request flags).
type DeliveryUnitReviewOutcome struct {
	Passed    bool
	ReviewRef string
	Summary   string
}

// DeliveryUnitCheckRunner executes real project verification checks on an
// isolated detached checkout of an assembled delivery unit.
type DeliveryUnitCheckRunner interface {
	RunChecks(ctx context.Context, req DeliveryUnitVerifyRequest) (DeliveryUnitCheckOutcome, error)
}

// projectScopedDeliveryUnitCheckRunner optionally reports whether a check
// runner has a trusted check configured for a specific project UUID so
// VerifyUnit can fail closed before Git verification, reservation, or checkout.
type projectScopedDeliveryUnitCheckRunner interface {
	HasProjectCheck(projectID string) bool
}

// DeliveryUnitReviewRunner executes real mandatory review (such as revmux) on
// an isolated detached checkout of an assembled delivery unit.
type DeliveryUnitReviewRunner interface {
	RunReview(ctx context.Context, req DeliveryUnitVerifyRequest) (DeliveryUnitReviewOutcome, error)
}

// DeliveryGroupServiceOption configures optional trusted runners or test-only
// delivery targets on DeliveryGroupService.
type DeliveryGroupServiceOption func(*DeliveryGroupService)

// WithDeliveryUnitTarget wires an external delivery unit target (nil in
// production local-only mode; test-only recipient in tests).
func WithDeliveryUnitTarget(target DeliveryUnitTarget) DeliveryGroupServiceOption {
	return func(s *DeliveryGroupService) {
		s.target = target
		if s.inspector == nil && target != nil {
			if insp, ok := target.(DeliveryUnitTargetInspector); ok {
				s.inspector = insp
			}
		}
	}
}

// WithDeliveryUnitInspector wires an explicit read-only target inspector for
// reconciling unknown unit deliveries.
func WithDeliveryUnitInspector(inspector DeliveryUnitTargetInspector) DeliveryGroupServiceOption {
	return func(s *DeliveryGroupService) {
		s.inspector = inspector
	}
}

// WithDeliveryUnitCheckRunner wires a trusted project check runner for
// verifying combined, rebased, or conflict-resolved delivery units.
func WithDeliveryUnitCheckRunner(runner DeliveryUnitCheckRunner) DeliveryGroupServiceOption {
	return func(s *DeliveryGroupService) {
		s.checkRunner = runner
	}
}

// WithDeliveryUnitReviewRunner wires a trusted revmux review runner for
// verifying delivery units when mandatory review is required.
func WithDeliveryUnitReviewRunner(runner DeliveryUnitReviewRunner) DeliveryGroupServiceOption {
	return func(s *DeliveryGroupService) {
		s.reviewRunner = runner
	}
}

// DeliveryGroupService coordinates isolated local Git preparation, live drift
// inspection, trusted verification, Epic 8 policy enforcement, write-ahead
// fenced delivery dispatch, and post-failure reconciliation for Epic 8a
// delivery groups.
type DeliveryGroupService struct {
	store                      *store.Store
	workspaces                 *RequestWorkspaces
	target                     DeliveryUnitTarget
	inspector                  DeliveryUnitTargetInspector
	checkRunner                DeliveryUnitCheckRunner
	reviewRunner               DeliveryUnitReviewRunner
	beforePrepareLockHook      func(unitID string)
	afterPrepareRefPublishHook func(unitID string)
	afterPrepareGroupStepHook  func(stepIndex int, outcome PrepareDeliveryUnitOutcome) error
	beforeLiveGitEnrichHook    func(detail domain.DeliveryGroupDetail)
}

// NewDeliveryGroupService constructs a DeliveryGroupService. With no target
// option it operates strictly in local-only mode where external delivery fails
// closed without invoking any target.
func NewDeliveryGroupService(s *store.Store, w *RequestWorkspaces, opts ...DeliveryGroupServiceOption) *DeliveryGroupService {
	if w == nil && s != nil {
		w = NewRequestWorkspaces(s, s.DataDir())
	}
	svc := &DeliveryGroupService{
		store:      s,
		workspaces: w,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

// HasExternalTarget reports whether an external delivery unit target is wired.
// In production arteld this is always false.
func (s *DeliveryGroupService) HasExternalTarget() bool {
	return s != nil && s.target != nil
}

// PrepareDeliveryUnitInput requests isolated local Git preparation for one
// delivery unit. ResolvedRevision is optional and records an explicitly
// conflict-resolved local commit descending from the target branch.
type PrepareDeliveryUnitInput struct {
	Actor            string
	GroupID          string
	UnitID           string
	IdempotencyKey   string
	ExpectedVersion  int64
	ResolvedRevision string
}

// PrepareDeliveryGroupInput requests isolated local Git preparation for all
// currently ready or drifted units in a delivery group in merge order.
type PrepareDeliveryGroupInput struct {
	Actor          string
	GroupID        string
	IdempotencyKey string
}

// PrepareDeliveryUnitOutcome summarizes what PrepareGroup did for one unit.
type PrepareDeliveryUnitOutcome struct {
	UnitID          string   `json:"unit_id"`
	UnitKey         string   `json:"unit_key"`
	Outcome         string   `json:"outcome"`
	ReadinessState  string   `json:"readiness_state"`
	ConflictSummary string   `json:"conflict_summary,omitempty"`
	BlockingReasons []string `json:"blocking_reasons,omitempty"`
}

// PrepareDeliveryGroupReport returns the live group detail and per-unit
// preparation outcomes after PrepareGroup.
type PrepareDeliveryGroupReport struct {
	Group domain.DeliveryGroupDetail   `json:"group"`
	Units []PrepareDeliveryUnitOutcome `json:"units"`
}

// DeliveryUnitGitInspection reports read-only live Git drift status for one unit.
type DeliveryUnitGitInspection struct {
	UnitID                string `json:"unit_id"`
	UnitKey               string `json:"unit_key"`
	DeliveryBranch        string `json:"delivery_branch,omitempty"`
	RecordedBaseRevision  string `json:"recorded_base_revision,omitempty"`
	RecordedHeadRevision  string `json:"recorded_head_revision,omitempty"`
	LiveTargetHead        string `json:"live_target_head"`
	LiveDeliveryHead      string `json:"live_delivery_head,omitempty"`
	DeliveryBranchExists  bool   `json:"delivery_branch_exists"`
	DeliveryBranchMatches bool   `json:"delivery_branch_matches"`
	BaseDrifted           bool   `json:"base_drifted"`
	NeedsReassembly       bool   `json:"needs_reassembly"`
}

// DeliveryGroupGitInspection reports live read-only Git status across a group.
type DeliveryGroupGitInspection struct {
	GroupID        string                      `json:"group_id"`
	TargetBranch   string                      `json:"target_branch"`
	LiveTargetHead string                      `json:"live_target_head"`
	Units          []DeliveryUnitGitInspection `json:"units"`
}

// VerifyDeliveryUnitInput triggers trusted daemon-side verification for one
// assembled delivery unit. It intentionally accepts NO client-supplied check or
// review success flags.
type VerifyDeliveryUnitInput struct {
	Actor           string
	GroupID         string
	UnitID          string
	IdempotencyKey  string
	ExpectedVersion int64
}

// DeliverDeliveryUnitInput requests one external delivery action for one
// assembled, verified delivery unit.
type DeliverDeliveryUnitInput struct {
	Actor             string
	GroupID           string
	UnitID            string
	IdempotencyKey    string
	Action            domain.DeliveryAction
	BaseRevision      string
	AssembledRevision string
}

// DeliverDeliveryGroupInput executes one delivery action across eligible units
// in a delivery group in topological merge order, skipping already-succeeded
// units and halting on any uncertain outcome.
type DeliverDeliveryGroupInput struct {
	Actor          string
	GroupID        string
	IdempotencyKey string
	Action         domain.DeliveryAction
}

// DeliverDeliveryUnitOutcome reports the per-unit result inside DeliverGroup.
type DeliverDeliveryUnitOutcome struct {
	UnitID          string                       `json:"unit_id"`
	UnitKey         string                       `json:"unit_key"`
	Outcome         string                       `json:"outcome"`
	Delivery        *domain.DeliveryUnitDelivery `json:"delivery,omitempty"`
	ErrorCode       string                       `json:"error_code,omitempty"`
	ErrorMessage    string                       `json:"error_message,omitempty"`
	BlockingReasons []string                     `json:"blocking_reasons,omitempty"`
}

// DeliverDeliveryGroupReport returns the live group detail and per-unit
// delivery outcomes after DeliverGroup.
type DeliverDeliveryGroupReport struct {
	Group domain.DeliveryGroupDetail   `json:"group"`
	Units []DeliverDeliveryUnitOutcome `json:"units"`
}

// ResolveDeliveryUnitInput records an owner's manual reconciliation of one
// unknown delivery unit outcome.
type ResolveDeliveryUnitInput struct {
	Actor           string
	GroupID         string
	UnitID          string
	DeliveryID      string
	IdempotencyKey  string
	ExpectedVersion int64
	Resolution      string
	Reason          string
	ExternalRef     string
}

// ReconcileDeliveryUnitInput reconciles one unknown unit delivery using the
// configured read-only DeliveryUnitTargetInspector.
type ReconcileDeliveryUnitInput struct {
	Actor          string
	GroupID        string
	UnitID         string
	DeliveryID     string
	IdempotencyKey string
}

// ReconcileDeliveryGroupInput reconciles all unknown unit deliveries in a group
// using the configured read-only DeliveryUnitTargetInspector.
type ReconcileDeliveryGroupInput struct {
	Actor          string
	GroupID        string
	IdempotencyKey string
}

// ReconcileDeliveryOutcome summarizes one delivery reconciled by ReconcileGroup.
type ReconcileDeliveryOutcome struct {
	UnitID     string                      `json:"unit_id"`
	UnitKey    string                      `json:"unit_key"`
	DeliveryID string                      `json:"delivery_id"`
	Status     string                      `json:"status"`
	Delivery   domain.DeliveryUnitDelivery `json:"delivery"`
	Reason     string                      `json:"reason,omitempty"`
}

// ReconcileDeliveryGroupReport returns the updated group state and all
// reconciliation outcomes after ReconcileGroup.
type ReconcileDeliveryGroupReport struct {
	Group      domain.DeliveryGroupDetail `json:"group"`
	Reconciled []ReconcileDeliveryOutcome `json:"reconciled"`
}

// ImportDeliveryGroupDecisionInput imports an isolated agent's structured
// decision response bound to an exported DeliveryGroupDecisionPacket.
type ImportDeliveryGroupDecisionInput struct {
	Actor          string
	GroupID        string
	IdempotencyKey string
	Response       domain.DeliveryGroupDecisionResponse
}

// BuildDecisionPacket exports a credential-free, version- and digest-bound task
// packet for an isolated agent to decide an auto-mode delivery group's strategy
// within live project rules without owner tokens or expanded grants.
func (s *DeliveryGroupService) BuildDecisionPacket(ctx context.Context, actor, groupID string) (domain.DeliveryGroupDecisionPacket, error) {
	if err := domain.AuthorizeDeliveryGroupActor(actor); err != nil {
		return domain.DeliveryGroupDecisionPacket{}, err
	}
	if !validCanonicalUUID(groupID) {
		return domain.DeliveryGroupDecisionPacket{}, domain.Invalid("canonical group UUID required")
	}
	detail, binding, err := s.store.DeliveryGroupRepoContext(ctx, groupID)
	if err != nil {
		return domain.DeliveryGroupDecisionPacket{}, err
	}
	if err := validateGroupEligibleForDecisionPacket(detail); err != nil {
		return domain.DeliveryGroupDecisionPacket{}, err
	}
	var packet domain.DeliveryGroupDecisionPacket
	readyMembers := readyWorktreeDeliveryMembers(binding.Members)
	err = s.workspaces.WithProjectLock(ctx, binding.ProjectRoot, func() error {
		if err := s.workspaces.VerifyDeliveryGroupRepoLocked(ctx, binding.ProjectRoot, binding.RepoCommonDir, readyMembers); err != nil {
			return err
		}
		liveTargetHead, err := s.workspaces.LookupTargetBranchHeadVerifiedLocked(ctx, binding.ProjectRoot, binding.RepoCommonDir, detail.Group.TargetBranch)
		if err != nil {
			return err
		}
		pkt, err := s.buildDecisionPacketFromDetailLocked(ctx, detail, binding, liveTargetHead)
		if err != nil {
			return err
		}
		packet = pkt
		return nil
	})
	if err != nil {
		return domain.DeliveryGroupDecisionPacket{}, err
	}
	return packet, nil
}

func (s *DeliveryGroupService) buildDecisionPacketFromDetailLocked(
	ctx context.Context,
	detail domain.DeliveryGroupDetail,
	binding store.DeliveryGroupRepoBinding,
	liveTargetHead string,
) (domain.DeliveryGroupDecisionPacket, error) {
	members := make([]domain.DeliveryGroupDecisionPacketMember, 0, len(detail.Members))
	fileOwners := map[string][]string{}
	for _, m := range detail.Members {
		files := []string{}
		if m.Readiness == domain.DeliveryMemberReadinessReady && m.BaseRevision != "" && m.VerifiedRevision != "" {
			listed, diffErr := s.workspaces.ListDeliveryRevisionChangedFilesVerifiedLocked(
				ctx, binding.ProjectRoot, binding.RepoCommonDir, m.BaseRevision, m.VerifiedRevision,
			)
			if diffErr != nil {
				return domain.DeliveryGroupDecisionPacket{}, diffErr
			}
			files = listed
			for _, f := range files {
				fileOwners[f] = append(fileOwners[f], m.RequestID)
			}
		}
		deps := append([]string{}, m.DependsOn...)
		if deps == nil {
			deps = []string{}
		}
		members = append(members, domain.DeliveryGroupDecisionPacketMember{
			RequestID:        m.RequestID,
			RequestState:     m.RequestState,
			Readiness:        m.Readiness,
			BlockedReason:    m.BlockedReason,
			DependsOn:        deps,
			BaseRevision:     m.BaseRevision,
			VerifiedRevision: m.VerifiedRevision,
			Branch:           m.Branch,
			ReviewRequired:   m.ReviewRequired,
			ReviewSatisfied:  m.ReviewSatisfied,
			ChangedFiles:     files,
		})
	}
	overlaps := buildOverlappingFiles(fileOwners)
	packet := domain.DeliveryGroupDecisionPacket{
		SchemaVersion:    domain.DeliveryGroupDecisionPacketSchema,
		GroupID:          detail.Group.ID,
		GroupVersion:     detail.Group.Version,
		ProjectID:        detail.Group.ProjectID,
		SelectionKind:    detail.Group.SelectionKind,
		GoalID:           detail.Group.GoalID,
		Goal:             detail.Group.Goal,
		TargetBranch:     detail.Group.TargetBranch,
		LiveTargetHead:   liveTargetHead,
		GroupingPolicy:   detail.GroupingPolicy,
		Permissions:      detail.Permissions,
		Members:          members,
		OverlappingFiles: overlaps,
	}
	packet.PacketDigest = domain.ComputeDeliveryGroupDecisionPacketDigest(packet)
	return packet, nil
}

// ImportAgentDecision validates an isolated agent's structured response against
// the live DeliveryGroupDecisionPacket (group version, grouping policy version,
// live permissions, target branch ref locked under Git, members, revisions, and
// digest) inside the SQLite write transaction and atomically records it under
// the live project policy rules. Version mismatches perform read-only receipt
// lookup only (never writing on a speculative future version).
func (s *DeliveryGroupService) ImportAgentDecision(ctx context.Context, in ImportDeliveryGroupDecisionInput) (domain.DeliveryGroupDetail, error) {
	if err := validateImportAgentDecisionInput(in); err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	resp := in.Response
	polVer := resp.GroupingPolicyVersion
	storeIn := store.RecordDeliveryGroupDecisionInput{
		Actor:                         in.Actor,
		ExpectedVersion:               resp.GroupVersion,
		ExpectedGroupingPolicyVersion: &polVer,
		PacketDigest:                  resp.PacketDigest,
		DecidedBy:                     domain.DeliveryDecisionSourceAgent,
		AgentLabel:                    resp.AgentLabel,
		Strategy:                      resp.Strategy,
		Explanation:                   resp.Explanation,
		Units:                         resp.Units,
	}

	// Strictly read-only receipt lookup first: exact replay returns saved
	// receipt; same key with different digest/payload returns 409 immediately
	// without mutating state.
	replayed, err := s.store.LookupDeliveryGroupDecisionReceipt(ctx, in.GroupID, in.IdempotencyKey, storeIn)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	if replayed != nil {
		var out domain.DeliveryGroupDetail
		if err := json.Unmarshal(replayed.Body, &out); err != nil {
			return domain.DeliveryGroupDetail{}, err
		}
		return s.enrichGroupWithLiveGit(ctx, in.Actor, out), nil
	}

	curDetail, binding, err := s.store.DeliveryGroupRepoContext(ctx, in.GroupID)
	if err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	if curDetail.Group.Version != resp.GroupVersion {
		return domain.DeliveryGroupDetail{}, domain.Conflict("agent decision response group_version does not match current group version")
	}

	var committedRes store.Result
	readyMembers := readyWorktreeDeliveryMembers(binding.Members)
	lockErr := s.workspaces.WithLockedDeliveryTargetBranchVerified(
		ctx, binding.ProjectRoot, binding.RepoCommonDir, curDetail.Group.TargetBranch, readyMembers,
		func(lockedTargetHead string) error {
			lockedIn := storeIn
			lockedIn.ValidateLiveDetail = func(txDetail domain.DeliveryGroupDetail) error {
				if err := validateGroupEligibleForDecisionPacket(txDetail); err != nil {
					return err
				}
				if txDetail.Group.Version != resp.GroupVersion || txDetail.GroupingPolicy.Version != resp.GroupingPolicyVersion {
					return domain.Conflict("agent decision response is stale or does not match current group decision packet")
				}
				livePacket, pktErr := s.buildDecisionPacketFromDetailLocked(ctx, txDetail, binding, lockedTargetHead)
				if pktErr != nil {
					return pktErr
				}
				if livePacket.PacketDigest != resp.PacketDigest {
					return domain.Conflict("agent decision response is stale or does not match current group decision packet")
				}
				return nil
			}
			var recErr error
			committedRes, recErr = s.store.RecordDeliveryGroupDecision(ctx, in.GroupID, in.IdempotencyKey, lockedIn)
			return recErr
		},
	)
	if lockErr != nil {
		return domain.DeliveryGroupDetail{}, lockErr
	}
	var updated domain.DeliveryGroupDetail
	if err := json.Unmarshal(committedRes.Body, &updated); err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	return s.enrichGroupWithLiveGit(ctx, in.Actor, updated), nil
}

func validateGroupEligibleForDecisionPacket(detail domain.DeliveryGroupDetail) error {
	if detail.Group.RequestedMode != domain.DeliveryGroupingModeAuto {
		return domain.Conflict("decision packet is only available for auto-mode delivery groups")
	}
	if !detail.GroupingPolicy.AllowsMode(domain.DeliveryGroupingModeAuto) {
		return domain.Conflict("auto grouping mode is currently disallowed by project grouping policy")
	}
	for _, u := range detail.Units {
		if len(u.Deliveries) > 0 {
			return domain.Conflict("cannot export decision packet after delivery attempts have started")
		}
		if u.Unit.AssemblyState != domain.DeliveryUnitAssemblyPending || u.Unit.DeliveryBranch != "" ||
			u.Unit.BaseRevision != "" || u.Unit.AssembledRevision != "" || u.Unit.HadConflict {
			return domain.Conflict("cannot export decision packet after unit assembly has started")
		}
		if len(u.Verifications) > 0 {
			return domain.Conflict("cannot export decision packet after unit verification has been recorded")
		}
	}
	return nil
}

func validateImportAgentDecisionInput(in ImportDeliveryGroupDecisionInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.IdempotencyKey) {
		return domain.Invalid("canonical group and idempotency UUIDs required")
	}
	r := in.Response
	if r.SchemaVersion != domain.DeliveryGroupDecisionResponseSchema {
		return domain.Invalid("unsupported agent decision response schema_version")
	}
	if r.GroupID != in.GroupID {
		return domain.Invalid("agent decision response group_id does not match target group")
	}
	if r.GroupVersion < 1 || r.GroupingPolicyVersion < 0 {
		return domain.Invalid("valid group_version and grouping_policy_version required")
	}
	if len(r.PacketDigest) != 64 {
		return domain.Invalid("valid 64-hex packet_digest required")
	}
	if strings.TrimSpace(r.AgentLabel) == "" {
		return domain.Invalid("non-empty agent_label required in agent decision response")
	}
	if !domain.ValidDeliveryGroupingStrategy(r.Strategy) {
		return domain.Invalid("unsupported grouping strategy")
	}
	if strings.TrimSpace(r.Explanation) == "" {
		return domain.Invalid("non-empty explanation required in agent decision response")
	}
	return nil
}

func buildOverlappingFiles(fileOwners map[string][]string) []domain.DeliveryGroupFileOverlap {
	out := []domain.DeliveryGroupFileOverlap{}
	for path, reqs := range fileOwners {
		if len(reqs) < 2 {
			continue
		}
		out = append(out, domain.DeliveryGroupFileOverlap{
			Path:       path,
			RequestIDs: append([]string{}, reqs...),
		})
	}
	slices.SortFunc(out, func(a, b domain.DeliveryGroupFileOverlap) int {
		return strings.Compare(a.Path, b.Path)
	})
	return out
}

const maxShowGroupLiveGitRetries = 2

// ShowGroup returns the full live view of a delivery group, enriching stored
// state with read-only live Git inspection against the exact loaded snapshot so
// stale bases, tampered branches, or concurrent re-assemblies are never
// reported as ready or verified alongside mismatched live SHAs.
func (s *DeliveryGroupService) ShowGroup(ctx context.Context, actor, groupID string) (domain.DeliveryGroupDetail, error) {
	if err := domain.AuthorizeDeliveryGroupActor(actor); err != nil {
		return domain.DeliveryGroupDetail{}, err
	}
	if !validCanonicalUUID(groupID) {
		return domain.DeliveryGroupDetail{}, domain.Invalid("canonical group UUID required")
	}
	for attempt := range maxShowGroupLiveGitRetries {
		detail, binding, err := s.store.DeliveryGroupRepoContext(ctx, groupID)
		if err != nil {
			return domain.DeliveryGroupDetail{}, err
		}
		if s.beforeLiveGitEnrichHook != nil {
			s.beforeLiveGitEnrichHook(detail)
		}
		insp, gitErr := s.inspectDetailGit(ctx, detail, binding)
		enriched := applyLiveGitInspection(detail, insp, gitErr)
		if gitErr != nil || !hasLiveGitUnitDrift(enriched) || attempt+1 >= maxShowGroupLiveGitRetries {
			return enriched, nil
		}
		latest, _, latestErr := s.store.DeliveryGroupRepoContext(ctx, groupID)
		if latestErr != nil || sameGroupUnitSnapshots(detail, latest) {
			return enriched, nil
		}
	}
	return domain.DeliveryGroupDetail{}, domain.Invalid("unable to load delivery group")
}

// ShowUnit returns the live view of one delivery unit within a group,
// incorporating live Git inspection and prerequisite readiness propagation.
func (s *DeliveryGroupService) ShowUnit(ctx context.Context, actor, groupID, unitID string) (domain.DeliveryUnitDetail, error) {
	if err := domain.AuthorizeDeliveryGroupActor(actor); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if !validCanonicalUUID(groupID) || !validCanonicalUUID(unitID) {
		return domain.DeliveryUnitDetail{}, domain.Invalid("canonical group and unit UUIDs required")
	}
	detail, err := s.ShowGroup(ctx, actor, groupID)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if u, ok := findUnitDetail(detail, unitID); ok {
		return u, nil
	}
	return domain.DeliveryUnitDetail{}, &domain.Error{Code: "not_found", Message: "delivery unit not found"}
}

func (s *DeliveryGroupService) enrichGroupWithLiveGit(ctx context.Context, actor string, detail domain.DeliveryGroupDetail) domain.DeliveryGroupDetail {
	if err := domain.AuthorizeDeliveryGroupActor(actor); err != nil {
		return applyLiveGitInspection(detail, DeliveryGroupGitInspection{}, err)
	}
	if s.beforeLiveGitEnrichHook != nil {
		s.beforeLiveGitEnrichHook(detail)
	}
	binding, err := s.store.DeliveryGroupRepoBinding(ctx, detail.Group.ID)
	if err != nil {
		return applyLiveGitInspection(detail, DeliveryGroupGitInspection{}, err)
	}
	insp, gitErr := s.inspectDetailGit(ctx, detail, binding)
	return applyLiveGitInspection(detail, insp, gitErr)
}

func hasLiveGitUnitDrift(detail domain.DeliveryGroupDetail) bool {
	for _, u := range detail.Units {
		if u.Git == nil {
			continue
		}
		if u.Git.BaseDrifted || (u.Unit.AssemblyState == domain.DeliveryUnitAssemblyAssembled && !u.Git.DeliveryBranchMatches) {
			return true
		}
	}
	return false
}

func sameGroupUnitSnapshots(a, b domain.DeliveryGroupDetail) bool {
	if a.Group.Version != b.Group.Version || len(a.Units) != len(b.Units) {
		return false
	}
	for i := range a.Units {
		ua, ub := a.Units[i].Unit, b.Units[i].Unit
		if ua.ID != ub.ID || ua.Version != ub.Version ||
			ua.AssemblyState != ub.AssemblyState ||
			ua.DeliveryBranch != ub.DeliveryBranch ||
			ua.BaseRevision != ub.BaseRevision ||
			ua.AssembledRevision != ub.AssembledRevision {
			return false
		}
	}
	return true
}

func applyLiveGitInspection(detail domain.DeliveryGroupDetail, insp DeliveryGroupGitInspection, gitErr error) domain.DeliveryGroupDetail {
	if gitErr != nil {
		msg := safeLiveGitError(gitErr)
		detail.Git = &domain.DeliveryGroupGitStatus{
			TargetBranch: detail.Group.TargetBranch,
			Healthy:      false,
			Error:        msg,
		}
		for i := range detail.Units {
			u := &detail.Units[i]
			u.Git = &domain.DeliveryUnitGitStatus{
				NeedsReassembly: true,
				Error:           msg,
			}
			applyGitInspectionFailureToUnit(u, msg)
		}
		detail.Status, detail.BlockingReasons = domain.ComputeDeliveryGroupStatus(detail.Group, detail.ModeAllowedNow, detail.Units)
		detail.BlockingReasons = append(detail.BlockingReasons, "live git inspection failed: "+msg)
		if detail.Status == domain.DeliveryGroupStatusReady {
			detail.Status = domain.DeliveryGroupStatusBlocked
		}
		return detail
	}

	detail.Git = &domain.DeliveryGroupGitStatus{
		TargetBranch:   insp.TargetBranch,
		LiveTargetHead: insp.LiveTargetHead,
		Healthy:        true,
	}
	gitByUnit := make(map[string]DeliveryUnitGitInspection, len(insp.Units))
	for _, ug := range insp.Units {
		gitByUnit[ug.UnitID] = ug
	}
	readinessByUnit := make(map[string]string, len(detail.Units))
	for i := range detail.Units {
		u := &detail.Units[i]
		ug, ok := gitByUnit[u.Unit.ID]
		if !ok {
			msg := "delivery unit snapshot changed during live git inspection"
			u.Git = &domain.DeliveryUnitGitStatus{
				LiveTargetHead:  insp.LiveTargetHead,
				NeedsReassembly: true,
				Error:           msg,
			}
			applyGitInspectionFailureToUnit(u, msg)
		} else {
			reconciled := reconcileUnitGitAgainstSnapshot(u.Unit, ug)
			u.Git = &domain.DeliveryUnitGitStatus{
				LiveTargetHead:        reconciled.LiveTargetHead,
				LiveDeliveryHead:      reconciled.LiveDeliveryHead,
				DeliveryBranchExists:  reconciled.DeliveryBranchExists,
				DeliveryBranchMatches: reconciled.DeliveryBranchMatches,
				BaseDrifted:           reconciled.BaseDrifted,
				NeedsReassembly:       reconciled.NeedsReassembly,
			}
			applyLiveGitToUnit(u, reconciled)
		}
		propagatePrerequisiteDrift(u, readinessByUnit)
		readinessByUnit[u.Unit.ID] = u.ReadinessState
	}
	detail.Status, detail.BlockingReasons = domain.ComputeDeliveryGroupStatus(detail.Group, detail.ModeAllowedNow, detail.Units)
	return detail
}

// reconcileUnitGitAgainstSnapshot cross-checks live Git heads directly against
// the exact unit snapshot being rendered so mismatched flags from another
// snapshot can never claim a stale revision is verified or ready.
func reconcileUnitGitAgainstSnapshot(u domain.DeliveryUnit, ug DeliveryUnitGitInspection) DeliveryUnitGitInspection {
	out := ug
	out.RecordedBaseRevision = u.BaseRevision
	out.RecordedHeadRevision = u.AssembledRevision
	out.BaseDrifted = u.BaseRevision != "" && ug.LiveTargetHead != u.BaseRevision
	if u.DeliveryBranch == "" {
		out.DeliveryBranchMatches = false
	} else {
		out.DeliveryBranchMatches = ug.DeliveryBranch == u.DeliveryBranch &&
			ug.DeliveryBranchExists &&
			ug.DeliveryBranchMatches &&
			u.AssembledRevision != "" &&
			ug.LiveDeliveryHead == u.AssembledRevision
	}
	out.NeedsReassembly = u.AssemblyState != domain.DeliveryUnitAssemblyAssembled ||
		out.BaseDrifted ||
		!out.DeliveryBranchMatches
	return out
}

func applyGitInspectionFailureToUnit(u *domain.DeliveryUnitDetail, msg string) {
	if u.Unit.AssemblyState == domain.DeliveryUnitAssemblyAssembled {
		u.Verification.Satisfied = false
		u.Verification.State = domain.DeliveryUnitVerificationStale
		u.Verification.MissingReasons = append(u.Verification.MissingReasons, "live git inspection failed: "+msg)
	}
	switch u.ReadinessState {
	case domain.DeliveryUnitReadinessReady,
		domain.DeliveryUnitReadinessReadyToAssemble,
		domain.DeliveryUnitReadinessAwaitingVerification:
		u.ReadinessState = domain.DeliveryUnitReadinessGitDrift
	}
	u.BlockingReasons = append(u.BlockingReasons, "live git inspection failed: "+msg)
}

func applyLiveGitToUnit(u *domain.DeliveryUnitDetail, ug DeliveryUnitGitInspection) {
	if u.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		if u.Unit.AssemblyState == domain.DeliveryUnitAssemblyConflict && ug.BaseDrifted {
			u.Unit.BaseChanged = true
			u.BlockingReasons = append(u.BlockingReasons,
				"target branch "+u.Unit.TargetBranch+" moved from "+u.Unit.BaseRevision+" to "+ug.LiveTargetHead+"; re-prepare on current base")
		}
		return
	}
	if !ug.BaseDrifted && ug.DeliveryBranchMatches {
		return
	}
	u.Verification.Satisfied = false
	u.Verification.State = domain.DeliveryUnitVerificationStale
	if ug.BaseDrifted {
		u.Unit.BaseChanged = true
		reason := "target branch " + u.Unit.TargetBranch + " moved from " + u.Unit.BaseRevision + " to " + ug.LiveTargetHead + "; re-assembly and fresh verification required"
		u.Verification.MissingReasons = append(u.Verification.MissingReasons, reason)
		u.BlockingReasons = append(u.BlockingReasons, reason)
	}
	if !ug.DeliveryBranchMatches {
		reason := "delivery branch " + u.Unit.DeliveryBranch + " does not match recorded assembled_revision"
		u.Verification.MissingReasons = append(u.Verification.MissingReasons, reason)
		u.BlockingReasons = append(u.BlockingReasons, reason)
		switch u.ReadinessState {
		case domain.DeliveryUnitReadinessReady,
			domain.DeliveryUnitReadinessReadyToAssemble,
			domain.DeliveryUnitReadinessAwaitingVerification,
			domain.DeliveryUnitReadinessBaseDrifted:
			u.ReadinessState = domain.DeliveryUnitReadinessGitDrift
		}
		return
	}
	switch u.ReadinessState {
	case domain.DeliveryUnitReadinessReady,
		domain.DeliveryUnitReadinessReadyToAssemble,
		domain.DeliveryUnitReadinessAwaitingVerification:
		u.ReadinessState = domain.DeliveryUnitReadinessBaseDrifted
	}
}

func propagatePrerequisiteDrift(u *domain.DeliveryUnitDetail, readinessByUnit map[string]string) {
	for _, depID := range u.Unit.DependsOnUnits {
		depState := readinessByUnit[depID]
		switch depState {
		case domain.DeliveryUnitReadinessGitDrift, domain.DeliveryUnitReadinessBlockedDependency:
			switch u.ReadinessState {
			case domain.DeliveryUnitReadinessReady,
				domain.DeliveryUnitReadinessReadyToAssemble,
				domain.DeliveryUnitReadinessAwaitingVerification,
				domain.DeliveryUnitReadinessBaseDrifted,
				domain.DeliveryUnitReadinessWaitingDependency:
				u.ReadinessState = domain.DeliveryUnitReadinessBlockedDependency
				u.BlockingReasons = append(u.BlockingReasons, "prerequisite unit "+depID+" is blocked ("+depState+")")
			}
		case domain.DeliveryUnitReadinessBaseDrifted, domain.DeliveryUnitReadinessWaitingDependency:
			switch u.ReadinessState {
			case domain.DeliveryUnitReadinessReady,
				domain.DeliveryUnitReadinessReadyToAssemble,
				domain.DeliveryUnitReadinessAwaitingVerification,
				domain.DeliveryUnitReadinessBaseDrifted:
				u.ReadinessState = domain.DeliveryUnitReadinessWaitingDependency
				u.BlockingReasons = append(u.BlockingReasons, "prerequisite unit "+depID+" is not ready ("+depState+")")
			}
		}
	}
}

func safeLiveGitError(err error) string {
	var dErr *domain.Error
	if errors.As(err, &dErr) && dErr.Message != "" {
		return dErr.Message
	}
	return "live git inspection unavailable"
}

// InspectGroupGit reads live target and delivery branch refs for every unit in
// a group without mutating Git or SQLite state.
func (s *DeliveryGroupService) InspectGroupGit(ctx context.Context, actor, groupID string) (DeliveryGroupGitInspection, error) {
	if err := domain.AuthorizeDeliveryGroupActor(actor); err != nil {
		return DeliveryGroupGitInspection{}, err
	}
	detail, binding, err := s.store.DeliveryGroupRepoContext(ctx, groupID)
	if err != nil {
		return DeliveryGroupGitInspection{}, err
	}
	return s.inspectDetailGit(ctx, detail, binding)
}

func (s *DeliveryGroupService) inspectDetailGit(
	ctx context.Context,
	detail domain.DeliveryGroupDetail,
	binding store.DeliveryGroupRepoBinding,
) (DeliveryGroupGitInspection, error) {
	var out DeliveryGroupGitInspection
	readyMembers := readyWorktreeDeliveryMembers(binding.Members)
	err := s.workspaces.WithProjectLock(ctx, binding.ProjectRoot, func() error {
		if err := s.workspaces.VerifyDeliveryGroupRepoLocked(ctx, binding.ProjectRoot, binding.RepoCommonDir, readyMembers); err != nil {
			return err
		}
		targetHead, err := s.workspaces.LookupTargetBranchHeadVerifiedLocked(ctx, binding.ProjectRoot, binding.RepoCommonDir, detail.Group.TargetBranch)
		if err != nil {
			return err
		}
		insp := DeliveryGroupGitInspection{
			GroupID:        detail.Group.ID,
			TargetBranch:   detail.Group.TargetBranch,
			LiveTargetHead: targetHead,
			Units:          make([]DeliveryUnitGitInspection, 0, len(detail.Units)),
		}
		for _, u := range detail.Units {
			gitStatus, err := s.workspaces.InspectDeliveryUnitGitVerifiedLocked(
				ctx, binding.ProjectRoot, binding.RepoCommonDir, u.Unit.TargetBranch, u.Unit.DeliveryBranch, u.Unit.BaseRevision, u.Unit.AssembledRevision,
			)
			if err != nil {
				return err
			}
			needsReassembly := u.Unit.AssemblyState != domain.DeliveryUnitAssemblyAssembled ||
				gitStatus.BaseDrifted || !gitStatus.DeliveryBranchMatches
			insp.Units = append(insp.Units, DeliveryUnitGitInspection{
				UnitID:                u.Unit.ID,
				UnitKey:               u.Unit.UnitKey,
				DeliveryBranch:        u.Unit.DeliveryBranch,
				RecordedBaseRevision:  u.Unit.BaseRevision,
				RecordedHeadRevision:  u.Unit.AssembledRevision,
				LiveTargetHead:        gitStatus.TargetBranchHead,
				LiveDeliveryHead:      gitStatus.DeliveryBranchHead,
				DeliveryBranchExists:  gitStatus.DeliveryBranchExists,
				DeliveryBranchMatches: gitStatus.DeliveryBranchMatches,
				BaseDrifted:           gitStatus.BaseDrifted,
				NeedsReassembly:       needsReassembly,
			})
		}
		out = insp
		return nil
	})
	if err != nil {
		return DeliveryGroupGitInspection{}, err
	}
	return out, nil
}

// PrepareUnit assembles one delivery unit in isolated local Git onto the
// current target branch tip without modifying the target branch, and persists
// the resulting assembly state (assembled or conflict) via
// Store.RecordDeliveryUnitAssembly. Idempotency receipts are keyed strictly by
// caller inputs (group, unit, expected_version, resolved_revision). Re-reading
// and reconciling any crash-recovery ref intent, version checking, Git assembly,
// and SQLite commit all execute under one continuous per-project lock so a
// concurrent competitor can never roll back a freshly committed branch tip.
func (s *DeliveryGroupService) PrepareUnit(ctx context.Context, in PrepareDeliveryUnitInput) (domain.DeliveryUnitDetail, error) {
	if err := validatePrepareUnitInput(in); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	opPath, opHash := prepareUnitOpReceiptKey(in)
	if replayed, found, err := s.lookupUnitDetailReceipt(ctx, in.IdempotencyKey, opPath, opHash); err != nil || found {
		return replayed, err
	}
	initialSources, err := s.store.DeliveryUnitSources(ctx, in.GroupID, in.UnitID)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if s.beforePrepareLockHook != nil {
		s.beforePrepareLockHook(in.UnitID)
	}
	var result domain.DeliveryUnitDetail
	err = s.workspaces.WithProjectLock(ctx, initialSources.ProjectRoot, func() error {
		var prepErr error
		result, prepErr = s.prepareUnitLocked(ctx, in, initialSources.ProjectRoot, opPath, opHash)
		return prepErr
	})
	return result, err
}

func (s *DeliveryGroupService) prepareUnitLocked(ctx context.Context, in PrepareDeliveryUnitInput, lockedProjectRoot, opPath, opHash string) (domain.DeliveryUnitDetail, error) {
	replay, token, savedCP, err := s.store.ReserveOrResumeDeliveryGroupOperation(ctx, in.IdempotencyKey, opPath, opHash)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if replay != nil {
		return decodeUnitDetailResult(*replay)
	}
	opRec := store.DeliveryGroupOperationReceipt{Key: in.IdempotencyKey, Path: opPath, Hash: opHash, Token: token}
	if len(savedCP) > 0 {
		return s.completeDeferredPrepareUnitDeleteLocked(ctx, in, lockedProjectRoot, opRec, savedCP)
	}

	persistedOp := false
	defer func() {
		if !persistedOp {
			s.releaseOpReceipt(opRec)
		}
	}()

	sources, err := s.loadAndReconcileUnitSourcesLocked(ctx, in.GroupID, in.UnitID, lockedProjectRoot)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	prep, err := buildUnitAssemblyPlan(in, sources)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}

	updated, deferredDelete, committedInSQLite, err := s.executeUnitAssemblyLocked(ctx, in, sources, prep, opRec)
	if committedInSQLite {
		persistedOp = true
	}
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if deferredDelete {
		body, marshalErr := json.Marshal(updated)
		if marshalErr != nil {
			return domain.DeliveryUnitDetail{}, marshalErr
		}
		persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.store.CompleteResumableDeliveryGroupOperation(persistCtx, opRec, 200, body); err != nil {
			return domain.DeliveryUnitDetail{}, err
		}
	}
	return updated, nil
}

func (s *DeliveryGroupService) completeDeferredPrepareUnitDeleteLocked(
	ctx context.Context,
	in PrepareDeliveryUnitInput,
	lockedProjectRoot string,
	opRec store.DeliveryGroupOperationReceipt,
	savedCP []byte,
) (domain.DeliveryUnitDetail, error) {
	completed := false
	defer func() {
		if !completed {
			s.suspendOpReceipt(opRec, savedCP)
		}
	}()
	var cp store.DeliveryUnitDeferredDeleteCheckpoint
	if err := json.Unmarshal(savedCP, &cp); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	sources, err := s.store.DeliveryUnitSources(ctx, in.GroupID, in.UnitID)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if sources.ProjectRoot != lockedProjectRoot {
		return domain.DeliveryUnitDetail{}, domain.Conflict("project repository identity changed")
	}
	readyMembers := readyWorktreeDeliveryMembers(sources.Members)
	if err := s.workspaces.VerifyDeliveryGroupRepoLocked(ctx, sources.ProjectRoot, sources.RepoCommonDir, readyMembers); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	// Complete only the deferred delete belonging to this exact committed
	// conflict receipt; never touch a newer branch tip assembled by another request.
	if sources.RefIntent != nil &&
		sources.RefIntent.Operation == store.DeliveryUnitRefIntentDelete &&
		sources.RefIntent.DeliveryBranch == cp.DeliveryBranch &&
		sources.RefIntent.PreviousRevision == cp.DeletePreviousRevision {
		if err := s.workspaces.ReconcileDeliveryUnitRefIntentLocked(ctx, sources.ProjectRoot, sources.RepoCommonDir, readyMembers, *sources.RefIntent); err != nil {
			return domain.DeliveryUnitDetail{}, err
		}
		if err := s.store.ClearDeliveryUnitRefIntent(
			ctx, in.UnitID, store.DeliveryUnitRefIntentDelete, cp.DeletePreviousRevision, "",
		); err != nil {
			return domain.DeliveryUnitDetail{}, err
		}
	}
	body, err := json.Marshal(cp.Unit)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.CompleteDeliveryGroupOperation(persistCtx, opRec, 200, body); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	completed = true
	return cp.Unit, nil
}

type unitAssemblyPlan struct {
	wtMembers            []worktree.DeliverySourceMember
	deliveryBranch       string
	expectedPrevRev      string
	expectedConflictBase string
}

func buildUnitAssemblyPlan(in PrepareDeliveryUnitInput, sources store.DeliveryUnitSources) (unitAssemblyPlan, error) {
	if err := domain.CheckVersion(in.ExpectedVersion, sources.UnitDetail.Unit.Version); err != nil {
		return unitAssemblyPlan{}, err
	}
	if err := validateUnitReadyForPreparation(sources); err != nil {
		return unitAssemblyPlan{}, err
	}
	expectedConflictBase, err := validateConflictResolutionPreconditions(sources, in.ResolvedRevision)
	if err != nil {
		return unitAssemblyPlan{}, err
	}
	wtMembers, err := toWorktreeDeliveryMembers(sources.Members)
	if err != nil {
		return unitAssemblyPlan{}, err
	}
	deliveryBranch, err := worktree.DeliveryUnitBranchName(in.GroupID, sources.UnitDetail.Unit.UnitKey)
	if err != nil {
		return unitAssemblyPlan{}, MapWorkspaceAPIError(err)
	}
	expectedPrevRev, err := expectedPreviousUnitRevision(sources.UnitDetail.Unit, deliveryBranch)
	if err != nil {
		return unitAssemblyPlan{}, err
	}
	return unitAssemblyPlan{
		wtMembers:            wtMembers,
		deliveryBranch:       deliveryBranch,
		expectedPrevRev:      expectedPrevRev,
		expectedConflictBase: expectedConflictBase,
	}, nil
}

func (s *DeliveryGroupService) executeUnitAssemblyLocked(
	ctx context.Context,
	in PrepareDeliveryUnitInput,
	sources store.DeliveryUnitSources,
	plan unitAssemblyPlan,
	opRec store.DeliveryGroupOperationReceipt,
) (domain.DeliveryUnitDetail, bool, bool, error) {
	var (
		updated           domain.DeliveryUnitDetail
		deferredDelete    bool
		committedInSQLite bool
	)
	storeKey := deriveUnitIdempotencyKey(in.IdempotencyKey, "record-assembly", in.UnitID)
	_, err := s.workspaces.AssembleDeliveryUnitLocked(ctx, worktree.AssembleDeliveryUnitInput{
		ProjectRoot:              sources.ProjectRoot,
		ExpectedRepoCommonDir:    sources.RepoCommonDir,
		TargetBranch:             sources.UnitDetail.Unit.TargetBranch,
		DeliveryBranch:           plan.deliveryBranch,
		ExpectedPreviousRevision: plan.expectedPrevRev,
		ExpectedConflictBase:     plan.expectedConflictBase,
		Members:                  plan.wtMembers,
		ResolvedRevision:         in.ResolvedRevision,
		SavePublishIntent: func(prevRev, targetRev string) error {
			return s.store.SaveDeliveryUnitRefIntent(ctx, store.DeliveryUnitRefIntent{
				UnitID:           in.UnitID,
				GroupID:          in.GroupID,
				DeliveryBranch:   plan.deliveryBranch,
				Operation:        store.DeliveryUnitRefIntentPublish,
				PreviousRevision: prevRev,
				TargetRevision:   targetRev,
			})
		},
		ClearPublishIntent: func(prevRev, targetRev string) error {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return s.store.ClearDeliveryUnitRefIntent(cleanCtx, in.UnitID, store.DeliveryUnitRefIntentPublish, prevRev, targetRev)
		},
		ClearDeleteIntent: func(prevRev string) error {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return s.store.ClearDeliveryUnitRefIntent(cleanCtx, in.UnitID, store.DeliveryUnitRefIntentDelete, prevRev, "")
		},
	}, func(asmRes worktree.AssembleDeliveryUnitResult) error {
		if s.afterPrepareRefPublishHook != nil {
			s.afterPrepareRefPublishHook(in.UnitID)
		}
		storeIn := store.RecordDeliveryUnitAssemblyInput{
			Actor:             in.Actor,
			ExpectedVersion:   in.ExpectedVersion,
			Outcome:           asmRes.Outcome,
			BaseRevision:      asmRes.BaseRevision,
			AssembledRevision: asmRes.AssembledRevision,
			DeliveryBranch:    asmRes.DeliveryBranch,
			HadConflict:       asmRes.HadConflict,
			ConflictSummary:   asmRes.ConflictSummary,
			ReceiptOverride:   &opRec,
		}
		res, recErr := s.store.RecordDeliveryUnitAssembly(ctx, in.GroupID, in.UnitID, storeKey, storeIn)
		if recErr != nil {
			return recErr
		}
		committedInSQLite = true
		deferredDelete = res.Status == store.DeliveryReceiptResumableStatus
		return json.Unmarshal(res.Body, &updated)
	})
	return updated, deferredDelete, committedInSQLite, err
}

func (s *DeliveryGroupService) loadAndReconcileUnitSourcesLocked(ctx context.Context, groupID, unitID, lockedProjectRoot string) (store.DeliveryUnitSources, error) {
	sources, err := s.store.DeliveryUnitSources(ctx, groupID, unitID)
	if err != nil {
		return store.DeliveryUnitSources{}, err
	}
	if sources.ProjectRoot != lockedProjectRoot {
		return store.DeliveryUnitSources{}, domain.Conflict("project repository identity changed")
	}
	readyMembers := readyWorktreeDeliveryMembers(sources.Members)
	if err := s.workspaces.VerifyDeliveryGroupRepoLocked(ctx, sources.ProjectRoot, sources.RepoCommonDir, readyMembers); err != nil {
		return store.DeliveryUnitSources{}, err
	}
	if sources.RefIntent == nil {
		return sources, nil
	}
	intent := *sources.RefIntent
	u := sources.UnitDetail.Unit
	// Never roll back a publish intent whose target revision is already durably
	// committed as the live assembled revision for this unit.
	alreadyCommitted := intent.Operation == store.DeliveryUnitRefIntentPublish &&
		u.AssemblyState == domain.DeliveryUnitAssemblyAssembled &&
		u.DeliveryBranch == intent.DeliveryBranch &&
		u.AssembledRevision == intent.TargetRevision
	if !alreadyCommitted {
		if err := s.workspaces.ReconcileDeliveryUnitRefIntentLocked(ctx, sources.ProjectRoot, sources.RepoCommonDir, readyMembers, intent); err != nil {
			return store.DeliveryUnitSources{}, err
		}
	}
	if err := s.store.ClearDeliveryUnitRefIntent(
		ctx, intent.UnitID, intent.Operation, intent.PreviousRevision, intent.TargetRevision,
	); err != nil {
		return store.DeliveryUnitSources{}, err
	}
	return s.store.DeliveryUnitSources(ctx, groupID, unitID)
}

type prepareGroupCheckpoint struct {
	TargetHead string                 `json:"target_head"`
	Steps      []prepareGroupStepPlan `json:"steps"`
}

type prepareGroupStepPlan struct {
	UnitID         string                      `json:"unit_id"`
	UnitKey        string                      `json:"unit_key"`
	InitialVersion int64                       `json:"initial_version"`
	Planned        bool                        `json:"planned"`
	Done           bool                        `json:"done"`
	Outcome        *PrepareDeliveryUnitOutcome `json:"outcome,omitempty"`
}

// PrepareGroup prepares all eligible pending, conflicted, or base-drifted units
// of a delivery group in topological merge order while cleanly skipping units
// blocked on unfinished/blocked members, dependencies, or existing deliveries.
// Caller idempotency keys are reserved with a durable step checkpoint before
// mutating any unit so mid-batch failures or restarts resume with the original
// unit versions and skipped outcomes instead of colliding or touching skipped
// units.
func (s *DeliveryGroupService) PrepareGroup(ctx context.Context, in PrepareDeliveryGroupInput) (PrepareDeliveryGroupReport, error) {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return PrepareDeliveryGroupReport{}, err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.IdempotencyKey) {
		return PrepareDeliveryGroupReport{}, domain.Invalid("canonical group and idempotency UUIDs required")
	}
	opPath, opHash := prepareGroupOpReceiptKey(in)
	if replayed, found, err := s.lookupPrepareGroupReceipt(ctx, in.IdempotencyKey, opPath, opHash); err != nil || found {
		return replayed, err
	}
	initial, binding, err := s.store.DeliveryGroupRepoContext(ctx, in.GroupID)
	if err != nil {
		return PrepareDeliveryGroupReport{}, err
	}

	replay, token, savedCP, err := s.store.ReserveOrResumeDeliveryGroupOperation(ctx, in.IdempotencyKey, opPath, opHash)
	if err != nil {
		return PrepareDeliveryGroupReport{}, err
	}
	if replay != nil {
		return decodePrepareGroupResult(*replay)
	}
	opRec := store.DeliveryGroupOperationReceipt{Key: in.IdempotencyKey, Path: opPath, Hash: opHash, Token: token}
	return s.runCheckpointedPrepareGroup(ctx, in, initial, binding, opRec, savedCP)
}

func (s *DeliveryGroupService) runCheckpointedPrepareGroup(
	ctx context.Context,
	in PrepareDeliveryGroupInput,
	initial domain.DeliveryGroupDetail,
	binding store.DeliveryGroupRepoBinding,
	opRec store.DeliveryGroupOperationReceipt,
	savedCP []byte,
) (PrepareDeliveryGroupReport, error) {
	var (
		cp            prepareGroupCheckpoint
		latestCPBytes []byte
		hasCheckpoint bool
		committedOp   bool
	)
	defer func() {
		if committedOp {
			return
		}
		if hasCheckpoint {
			s.suspendOpReceipt(opRec, latestCPBytes)
			return
		}
		s.releaseOpReceipt(opRec)
	}()

	if len(savedCP) > 0 {
		if err := json.Unmarshal(savedCP, &cp); err != nil {
			return PrepareDeliveryGroupReport{}, err
		}
		latestCPBytes = savedCP
		hasCheckpoint = true
	} else {
		var err error
		cp, latestCPBytes, err = s.initPrepareGroupCheckpoint(ctx, in.GroupID, initial, binding, opRec)
		if err != nil {
			return PrepareDeliveryGroupReport{}, err
		}
		hasCheckpoint = true
	}

	for i := range cp.Steps {
		if cp.Steps[i].Done && cp.Steps[i].Outcome != nil {
			continue
		}
		var err error
		latestCPBytes, err = s.advancePrepareGroupStep(ctx, in, binding, opRec, &cp, i, latestCPBytes)
		if err != nil {
			return PrepareDeliveryGroupReport{}, err
		}
	}

	return s.finalizePrepareGroupReport(ctx, in, opRec, cp, &committedOp)
}

func (s *DeliveryGroupService) advancePrepareGroupStep(
	ctx context.Context,
	in PrepareDeliveryGroupInput,
	binding store.DeliveryGroupRepoBinding,
	opRec store.DeliveryGroupOperationReceipt,
	cp *prepareGroupCheckpoint,
	idx int,
	latestCPBytes []byte,
) ([]byte, error) {
	if !cp.Steps[idx].Planned {
		planned, err := s.planPrepareGroupUnit(ctx, in.GroupID, binding, cp.TargetHead, cp.Steps[idx].UnitID, nil)
		if err != nil {
			return latestCPBytes, err
		}
		cp.Steps[idx] = planned
		nextBytes, err := s.savePrepareGroupCheckpoint(opRec, *cp)
		if err != nil {
			return latestCPBytes, err
		}
		latestCPBytes = nextBytes
		if cp.Steps[idx].Done && cp.Steps[idx].Outcome != nil {
			if s.afterPrepareGroupStepHook != nil {
				if hookErr := s.afterPrepareGroupStepHook(idx, *cp.Steps[idx].Outcome); hookErr != nil {
					return latestCPBytes, hookErr
				}
			}
			return latestCPBytes, nil
		}
	}
	outcome, err := s.executePlannedPrepareStep(ctx, in, cp.Steps[idx])
	if err != nil {
		return latestCPBytes, err
	}
	cp.Steps[idx].Done = true
	cp.Steps[idx].Outcome = &outcome
	nextBytes, err := s.savePrepareGroupCheckpoint(opRec, *cp)
	if err != nil {
		return latestCPBytes, err
	}
	latestCPBytes = nextBytes
	if s.afterPrepareGroupStepHook != nil {
		if hookErr := s.afterPrepareGroupStepHook(idx, outcome); hookErr != nil {
			return latestCPBytes, hookErr
		}
	}
	return latestCPBytes, nil
}

func (s *DeliveryGroupService) initPrepareGroupCheckpoint(
	ctx context.Context,
	groupID string,
	initial domain.DeliveryGroupDetail,
	binding store.DeliveryGroupRepoBinding,
	opRec store.DeliveryGroupOperationReceipt,
) (prepareGroupCheckpoint, []byte, error) {
	if err := validateGroupOperable(initial); err != nil {
		return prepareGroupCheckpoint{}, nil, err
	}
	targetHead, err := s.lookupVerifiedGroupTargetHead(ctx, binding, initial.Group.TargetBranch)
	if err != nil {
		return prepareGroupCheckpoint{}, nil, err
	}
	cp := prepareGroupCheckpoint{
		TargetHead: targetHead,
		Steps:      make([]prepareGroupStepPlan, 0, len(initial.Units)),
	}
	unfinishedUnits := make(map[string]bool, len(initial.Units))
	for _, initUnit := range initial.Units {
		step, err := s.planPrepareGroupUnit(ctx, groupID, binding, targetHead, initUnit.Unit.ID, unfinishedUnits)
		if err != nil {
			return prepareGroupCheckpoint{}, nil, err
		}
		if !step.Done {
			unfinishedUnits[step.UnitID] = true
		}
		cp.Steps = append(cp.Steps, step)
	}
	cpBytes, err := s.savePrepareGroupCheckpoint(opRec, cp)
	if err != nil {
		return prepareGroupCheckpoint{}, nil, err
	}
	return cp, cpBytes, nil
}

func hasUnfinishedPrerequisite(sources store.DeliveryUnitSources, unfinishedUnits map[string]bool) bool {
	if len(unfinishedUnits) == 0 {
		return false
	}
	for _, depID := range sources.UnitDetail.Unit.DependsOnUnits {
		if unfinishedUnits[depID] {
			return true
		}
	}
	for _, prereq := range sources.Prerequisites {
		if unfinishedUnits[prereq.Unit.ID] {
			return true
		}
	}
	return false
}

func (s *DeliveryGroupService) planPrepareGroupUnit(
	ctx context.Context,
	groupID string,
	binding store.DeliveryGroupRepoBinding,
	targetHead, unitID string,
	unfinishedUnits map[string]bool,
) (prepareGroupStepPlan, error) {
	sources, err := s.store.DeliveryUnitSources(ctx, groupID, unitID)
	if err != nil {
		return prepareGroupStepPlan{}, err
	}
	if sources.ProjectRoot != binding.ProjectRoot {
		return prepareGroupStepPlan{}, domain.Conflict("project repository identity changed")
	}
	expectedCommonDir := sources.RepoCommonDir
	if expectedCommonDir == "" {
		expectedCommonDir = binding.RepoCommonDir
	}
	u := sources.UnitDetail
	base := prepareGroupStepPlan{
		UnitID:         u.Unit.ID,
		UnitKey:        u.Unit.UnitKey,
		InitialVersion: u.Unit.Version,
		Planned:        true,
	}
	if state := activeOrFinalDeliveryState(u.Deliveries); state != "" {
		base.Done = true
		base.Outcome = &PrepareDeliveryUnitOutcome{
			UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "skipped_delivered", ReadinessState: u.ReadinessState,
		}
		return base, nil
	}
	if u.ReadinessState == domain.DeliveryUnitReadinessBlockedMember || u.ReadinessState == domain.DeliveryUnitReadinessWaitingMembers {
		base.Done = true
		base.Outcome = &PrepareDeliveryUnitOutcome{
			UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "skipped_not_ready",
			ReadinessState: u.ReadinessState, BlockingReasons: append([]string{}, u.BlockingReasons...),
		}
		return base, nil
	}
	if unfinishedUnits != nil && (hasUnfinishedPrerequisite(sources, unfinishedUnits) || u.ReadinessState == domain.DeliveryUnitReadinessWaitingDependency) {
		// Any direct or transitive prerequisite scheduled for preparation in this
		// batch may change readiness (e.g. awaiting_verification or conflict);
		// defer final classification until its turn in merge order.
		base.Planned = false
		return base, nil
	}
	if isUnreadyForAssembly(u.ReadinessState) {
		base.Done = true
		base.Outcome = &PrepareDeliveryUnitOutcome{
			UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "skipped_not_ready",
			ReadinessState: u.ReadinessState, BlockingReasons: append([]string{}, u.BlockingReasons...),
		}
		return base, nil
	}
	if sources.RefIntent == nil && u.Unit.AssemblyState == domain.DeliveryUnitAssemblyAssembled && u.Unit.BaseRevision == targetHead {
		upToDate, err := s.isUnitGitUpToDate(ctx, sources, expectedCommonDir)
		if err != nil {
			return prepareGroupStepPlan{}, err
		}
		if upToDate {
			base.Done = true
			base.Outcome = &PrepareDeliveryUnitOutcome{
				UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "up_to_date", ReadinessState: u.ReadinessState,
			}
			return base, nil
		}
	}
	return base, nil
}

func (s *DeliveryGroupService) lookupVerifiedGroupTargetHead(
	ctx context.Context,
	binding store.DeliveryGroupRepoBinding,
	targetBranch string,
) (string, error) {
	var targetHead string
	readyMembers := readyWorktreeDeliveryMembers(binding.Members)
	err := s.workspaces.WithProjectLock(ctx, binding.ProjectRoot, func() error {
		if err := s.workspaces.VerifyDeliveryGroupRepoLocked(ctx, binding.ProjectRoot, binding.RepoCommonDir, readyMembers); err != nil {
			return err
		}
		head, err := s.workspaces.LookupTargetBranchHeadVerifiedLocked(ctx, binding.ProjectRoot, binding.RepoCommonDir, targetBranch)
		if err != nil {
			return err
		}
		targetHead = head
		return nil
	})
	return targetHead, err
}

func (s *DeliveryGroupService) isUnitGitUpToDate(
	ctx context.Context,
	sources store.DeliveryUnitSources,
	expectedCommonDir string,
) (bool, error) {
	var upToDate bool
	u := sources.UnitDetail.Unit
	readyMembers := readyWorktreeDeliveryMembers(sources.Members)
	err := s.workspaces.WithProjectLock(ctx, sources.ProjectRoot, func() error {
		if err := s.workspaces.VerifyDeliveryGroupRepoLocked(ctx, sources.ProjectRoot, expectedCommonDir, readyMembers); err != nil {
			return err
		}
		gitStatus, err := s.workspaces.InspectDeliveryUnitGitVerifiedLocked(
			ctx, sources.ProjectRoot, expectedCommonDir, u.TargetBranch, u.DeliveryBranch, u.BaseRevision, u.AssembledRevision,
		)
		if err != nil {
			return err
		}
		upToDate = !gitStatus.BaseDrifted && gitStatus.DeliveryBranchMatches
		return nil
	})
	return upToDate, err
}

func (s *DeliveryGroupService) executePlannedPrepareStep(
	ctx context.Context,
	in PrepareDeliveryGroupInput,
	step prepareGroupStepPlan,
) (PrepareDeliveryUnitOutcome, error) {
	unitKey := deriveUnitIdempotencyKey(in.IdempotencyKey, "prepare", step.UnitID)
	updated, err := s.PrepareUnit(ctx, PrepareDeliveryUnitInput{
		Actor:           in.Actor,
		GroupID:         in.GroupID,
		UnitID:          step.UnitID,
		IdempotencyKey:  unitKey,
		ExpectedVersion: step.InitialVersion,
	})
	if err != nil {
		return PrepareDeliveryUnitOutcome{}, err
	}
	outcome := "assembled"
	if updated.Unit.AssemblyState == domain.DeliveryUnitAssemblyConflict {
		outcome = "conflict"
	}
	return PrepareDeliveryUnitOutcome{
		UnitID:          updated.Unit.ID,
		UnitKey:         updated.Unit.UnitKey,
		Outcome:         outcome,
		ReadinessState:  updated.ReadinessState,
		ConflictSummary: updated.Unit.ConflictSummary,
		BlockingReasons: append([]string{}, updated.BlockingReasons...),
	}, nil
}

func (s *DeliveryGroupService) savePrepareGroupCheckpoint(opRec store.DeliveryGroupOperationReceipt, cp prepareGroupCheckpoint) ([]byte, error) {
	cpBytes, err := json.Marshal(cp)
	if err != nil {
		return nil, err
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.SaveDeliveryGroupOperationCheckpoint(persistCtx, opRec, cpBytes); err != nil {
		return nil, err
	}
	return cpBytes, nil
}

func (s *DeliveryGroupService) finalizePrepareGroupReport(
	ctx context.Context,
	in PrepareDeliveryGroupInput,
	opRec store.DeliveryGroupOperationReceipt,
	cp prepareGroupCheckpoint,
	committedOp *bool,
) (PrepareDeliveryGroupReport, error) {
	outcomes := make([]PrepareDeliveryUnitOutcome, 0, len(cp.Steps))
	for _, step := range cp.Steps {
		if step.Outcome != nil {
			outcomes = append(outcomes, *step.Outcome)
		}
	}
	finalDetail, err := s.store.DeliveryGroupDetail(ctx, in.GroupID)
	if err != nil {
		return PrepareDeliveryGroupReport{}, err
	}
	report := PrepareDeliveryGroupReport{
		Group: s.enrichGroupWithLiveGit(ctx, in.Actor, finalDetail),
		Units: outcomes,
	}
	body, err := json.Marshal(report)
	if err != nil {
		return PrepareDeliveryGroupReport{}, err
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.CompleteDeliveryGroupOperation(persistCtx, opRec, 200, body); err != nil {
		return PrepareDeliveryGroupReport{}, err
	}
	*committedOp = true
	return report, nil
}

// VerifyUnit runs trusted daemon-configured checks (and, when mandatory,
// trusted review) against an isolated detached checkout of an assembled unit,
// re-verifies live Git refs under lock, and records the real outcome via
// Store.RecordDeliveryUnitVerification. It never accepts caller-supplied
// check or review success flags, and idempotency receipts are keyed strictly by
// caller inputs before version checks or runner execution.
func (s *DeliveryGroupService) VerifyUnit(ctx context.Context, in VerifyDeliveryUnitInput) (domain.DeliveryUnitDetail, error) {
	if err := validateVerifyUnitInput(in); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	opPath, opHash := verifyUnitOpReceiptKey(in)
	if replayed, found, err := s.lookupUnitDetailReceipt(ctx, in.IdempotencyKey, opPath, opHash); err != nil || found {
		return replayed, err
	}
	sources, err := s.store.DeliveryUnitSources(ctx, in.GroupID, in.UnitID)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if err := validateVerifyUnitPreconditions(sources, in.ExpectedVersion, s.hasCheckRunnerForProject(sources.UnitDetail.Unit.ProjectID)); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	wtMembers, err := toWorktreeDeliveryMembers(sources.Members)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	u := sources.UnitDetail.Unit
	verifiedGit, err := s.workspaces.VerifyDeliveryUnitWithBinding(
		ctx, sources.ProjectRoot, sources.RepoCommonDir, u.TargetBranch, u.DeliveryBranch, u.BaseRevision, u.AssembledRevision, wtMembers,
	)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}

	replay, token, err := s.store.ReserveDeliveryGroupOperation(ctx, in.IdempotencyKey, opPath, opHash)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	if replay != nil {
		return decodeUnitDetailResult(*replay)
	}
	opRec := store.DeliveryGroupOperationReceipt{Key: in.IdempotencyKey, Path: opPath, Hash: opHash, Token: token}
	committedOp := false
	defer func() {
		if !committedOp {
			s.releaseOpReceipt(opRec)
		}
	}()

	checksOut, reviewPassed, reviewRef, err := s.runTrustedUnitVerification(ctx, sources, verifiedGit)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}

	var updated domain.DeliveryUnitDetail
	storeKey := deriveUnitIdempotencyKey(in.IdempotencyKey, "record-verify", in.UnitID)
	err = s.workspaces.WithVerifiedDeliveryUnitWithBinding(
		ctx, sources.ProjectRoot, sources.RepoCommonDir, u.TargetBranch, u.DeliveryBranch, u.BaseRevision, u.AssembledRevision, wtMembers, nil,
		func(_ worktree.VerifiedDeliveryUnitGit) error {
			res, recErr := s.store.RecordDeliveryUnitVerification(ctx, in.GroupID, in.UnitID, storeKey, store.RecordDeliveryUnitVerificationInput{
				Actor:           in.Actor,
				ReceiptOverride: &opRec,
				ExpectedVersion: in.ExpectedVersion,
				BaseRevision:    u.BaseRevision,
				HeadRevision:    u.AssembledRevision,
				ChecksPassed:    checksOut.Passed,
				ChecksSummary:   checksOut.Summary,
				ReviewPassed:    reviewPassed,
				ReviewRef:       reviewRef,
			})
			if recErr != nil {
				return recErr
			}
			return json.Unmarshal(res.Body, &updated)
		},
	)
	if err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	committedOp = true
	return updated, nil
}

func (s *DeliveryGroupService) hasCheckRunnerForProject(projectID string) bool {
	if s.checkRunner == nil {
		return false
	}
	if scoped, ok := s.checkRunner.(projectScopedDeliveryUnitCheckRunner); ok {
		return scoped.HasProjectCheck(projectID)
	}
	return true
}

func validateVerifyUnitPreconditions(sources store.DeliveryUnitSources, expectedVersion int64, hasCheckRunner bool) error {
	if err := validateGroupOperable(sources.GroupDetail); err != nil {
		return err
	}
	u := sources.UnitDetail.Unit
	if err := domain.CheckVersion(expectedVersion, u.Version); err != nil {
		return err
	}
	if u.AssemblyState != domain.DeliveryUnitAssemblyAssembled || u.DeliveryBranch == "" {
		return domain.Conflict("delivery unit must be assembled before verification")
	}
	if sources.UnitDetail.ReadinessState == domain.DeliveryUnitReadinessBlockedMember ||
		sources.UnitDetail.ReadinessState == domain.DeliveryUnitReadinessWaitingMembers {
		return domain.Conflict("delivery unit has unready member requests (" + sources.UnitDetail.ReadinessState + ")")
	}
	if !hasCheckRunner {
		return domain.Conflict("delivery unit verification runner is unavailable; unit remains awaiting verification")
	}
	return nil
}

func (s *DeliveryGroupService) runTrustedUnitVerification(
	ctx context.Context,
	sources store.DeliveryUnitSources,
	verifiedGit worktree.VerifiedDeliveryUnitGit,
) (DeliveryUnitCheckOutcome, bool, string, error) {
	u := sources.UnitDetail.Unit
	memberIDs := make([]string, len(sources.UnitDetail.Members))
	for i, m := range sources.UnitDetail.Members {
		memberIDs[i] = m.RequestID
	}
	var (
		checksOut    DeliveryUnitCheckOutcome
		reviewPassed bool
		reviewRef    string
	)
	err := s.workspaces.WithDeliveryUnitCheckout(ctx, verifiedGit, func(workdir string) error {
		req := DeliveryUnitVerifyRequest{
			ProjectID:         u.ProjectID,
			ProjectRoot:       verifiedGit.ProjectRoot,
			GroupID:           u.GroupID,
			UnitID:            u.ID,
			UnitKey:           u.UnitKey,
			TargetBranch:      u.TargetBranch,
			DeliveryBranch:    u.DeliveryBranch,
			BaseRevision:      u.BaseRevision,
			AssembledRevision: u.AssembledRevision,
			AssemblyKind:      u.AssemblyKind,
			Workdir:           workdir,
			ReviewRequired:    sources.UnitDetail.ReviewRequired,
			MemberRequestIDs:  memberIDs,
		}
		out, runErr := s.checkRunner.RunChecks(ctx, req)
		if runErr != nil {
			return runErr
		}
		out.Summary = sanitizeVerificationSummary(out.Summary, out.Passed)
		checksOut = out

		if out.Passed && sources.UnitDetail.ReviewRequired && s.reviewRunner != nil {
			revOut, revErr := s.reviewRunner.RunReview(ctx, req)
			if revErr != nil {
				return revErr
			}
			ref := sanitizeDeliveryRef(revOut.ReviewRef)
			if revOut.Passed && ref != "" {
				reviewPassed = true
				reviewRef = ref
			}
		}
		return nil
	})
	return checksOut, reviewPassed, reviewRef, err
}

// DeliverUnit executes one delivery action for a single prepared, verified
// DeliveryUnit while enforcing live Epic 8 permissions, exact verification,
// prerequisite merge order, live Git target+delivery ref locks, write-ahead
// fencing without an open SQLite transaction during target I/O, and uncertain
// outcome durability.
func (s *DeliveryGroupService) DeliverUnit(ctx context.Context, in DeliverDeliveryUnitInput) (domain.DeliveryUnitDelivery, error) {
	res, delivery, err := s.deliverUnit(ctx, in)
	if res != nil {
		var replayed domain.DeliveryUnitDelivery
		if unmarshalErr := json.Unmarshal(res.Body, &replayed); unmarshalErr != nil {
			return domain.DeliveryUnitDelivery{}, unmarshalErr
		}
		return replayed, deliveryOutcomeError(replayed)
	}
	return delivery, err
}

func deliveryOutcomeError(d domain.DeliveryUnitDelivery) error {
	switch d.State {
	case domain.RevisionDeliveryStateSucceeded:
		return nil
	case domain.RevisionDeliveryStateUnknown:
		reason := d.UnknownReason
		if reason == "" {
			reason = domain.RevisionDeliveryUnknownAmbiguousError
		}
		return &DeliveryUnitUncertainError{Delivery: d, Reason: reason}
	case domain.RevisionDeliveryStateNotApplied:
		return &DeliveryNotAppliedError{Reason: d.FailureReason}
	case domain.RevisionDeliveryStateInProgress:
		return domain.Conflict("delivery action is already in progress for this delivery unit")
	default:
		return domain.Conflict("unexpected delivery unit outcome state")
	}
}

// DeliverUnitResult executes DeliverUnit and returns the wire HTTP receipt,
// preserving verbatim bytes on idempotent replay and returning HTTP 200 with
// the durable DeliveryUnitDelivery record on succeeded, unknown, or not_applied
// outcomes.
func (s *DeliveryGroupService) DeliverUnitResult(ctx context.Context, in DeliverDeliveryUnitInput) (store.Result, error) {
	replay, delivery, err := s.deliverUnit(ctx, in)
	if replay != nil {
		return *replay, nil
	}
	if err != nil {
		var uncertain *DeliveryUnitUncertainError
		var notApplied *DeliveryNotAppliedError
		if !errors.As(err, &uncertain) && !errors.As(err, &notApplied) {
			return store.Result{}, err
		}
	}
	body, marshalErr := json.Marshal(delivery)
	if marshalErr != nil {
		return store.Result{}, marshalErr
	}
	return store.Result{Status: 200, Body: body}, nil
}

func (s *DeliveryGroupService) deliverUnit(ctx context.Context, in DeliverDeliveryUnitInput) (*store.Result, domain.DeliveryUnitDelivery, error) {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return nil, domain.DeliveryUnitDelivery{}, err
	}
	plan, err := s.store.PrepareDeliveryUnitAction(ctx, store.PrepareDeliveryUnitActionInput{
		Actor:                in.Actor,
		GroupID:              in.GroupID,
		UnitID:               in.UnitID,
		IdempotencyKey:       in.IdempotencyKey,
		Action:               in.Action,
		ExpectedBaseRevision: in.BaseRevision,
		ExpectedRevision:     in.AssembledRevision,
	})
	if err != nil {
		return nil, domain.DeliveryUnitDelivery{}, err
	}
	if plan.Replay != nil {
		return plan.Replay, domain.DeliveryUnitDelivery{}, nil
	}
	if s.target == nil {
		return nil, domain.DeliveryUnitDelivery{}, domain.Conflict("external delivery is disabled in local-only mode")
	}
	sources, err := s.store.DeliveryUnitSources(ctx, in.GroupID, in.UnitID)
	if err != nil {
		return nil, domain.DeliveryUnitDelivery{}, err
	}
	wtMembers, err := toWorktreeDeliveryMembers(sources.Members)
	if err != nil {
		return nil, domain.DeliveryUnitDelivery{}, err
	}
	wtPrereqs, err := toWorktreeDeliveryPrerequisites(sources.Prerequisites)
	if err != nil {
		return nil, domain.DeliveryUnitDelivery{}, err
	}
	return s.executeLockedUnitDelivery(ctx, in, plan, sources, wtMembers, wtPrereqs)
}

func (s *DeliveryGroupService) executeLockedUnitDelivery(
	ctx context.Context,
	in DeliverDeliveryUnitInput,
	plan store.DeliveryUnitDeliveryPlan,
	sources store.DeliveryUnitSources,
	wtMembers []worktree.DeliverySourceMember,
	wtPrereqs []worktree.DeliveryUnitPrerequisiteRef,
) (*store.Result, domain.DeliveryUnitDelivery, error) {
	var (
		replayed *store.Result
		outcome  domain.DeliveryUnitDelivery
		outErr   error
	)
	u := plan.UnitDetail.Unit
	if plan.ProjectRoot != sources.ProjectRoot ||
		(plan.RepoCommonDir != "" && sources.RepoCommonDir != "" && plan.RepoCommonDir != sources.RepoCommonDir) {
		return nil, domain.DeliveryUnitDelivery{}, domain.Conflict("project repository identity changed")
	}
	expectedCommonDir := plan.RepoCommonDir
	if expectedCommonDir == "" {
		expectedCommonDir = sources.RepoCommonDir
	}
	// Lock order matches RevisionDeliveryService:
	// 1) project workspace lock -> 2) Git verify-only ref locks on target_branch,
	// delivery_branch, AND all transitive prerequisite delivery branches ->
	// 3) per-project delivery policy lock.
	// BeginDeliveryUnitAction commits and closes SQLite before target I/O.
	lockErr := s.workspaces.WithVerifiedDeliveryUnitWithBinding(
		ctx, plan.ProjectRoot, expectedCommonDir, u.TargetBranch, u.DeliveryBranch, u.BaseRevision, u.AssembledRevision, wtMembers, wtPrereqs,
		func(_ worktree.VerifiedDeliveryUnitGit) error {
			return s.store.WithDeliveryPolicyLock(ctx, plan.Group.ProjectID, func() error {
				claimed, beginErr := s.store.BeginDeliveryUnitAction(ctx, store.BeginDeliveryUnitActionInput{
					Actor:                in.Actor,
					GroupID:              in.GroupID,
					UnitID:               in.UnitID,
					IdempotencyKey:       in.IdempotencyKey,
					Action:               in.Action,
					ExpectedBaseRevision: in.BaseRevision,
					ExpectedRevision:     in.AssembledRevision,
				})
				if beginErr != nil {
					return beginErr
				}
				if claimed.Replay != nil {
					replayed = claimed.Replay
					return nil
				}
				if ctx.Err() != nil {
					updated, finErr := s.finishUnitPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
						State:         domain.RevisionDeliveryStateNotApplied,
						FailureReason: "cancelled_before_dispatch",
					})
					if finErr != nil {
						outcome, outErr = claimed.Delivery, finErr
						return nil
					}
					outcome, outErr = updated, &DeliveryNotAppliedError{Reason: "cancelled_before_dispatch", Err: ctx.Err()}
					return nil
				}
				targetReq := buildUnitTargetRequest(plan.Group, claimed, sources.GroupDetail)
				receipt, callErr := s.target.DeliverUnit(ctx, targetReq)
				outcome, outErr = s.recordUnitTargetOutcome(claimed, receipt, callErr)
				return nil
			})
		},
	)
	if lockErr != nil {
		return nil, domain.DeliveryUnitDelivery{}, lockErr
	}
	if replayed != nil {
		return replayed, domain.DeliveryUnitDelivery{}, nil
	}
	return nil, outcome, outErr
}

type deliverGroupCounters struct {
	attempted        int
	alreadySucceeded int
	forbiddenCount   int
	skippedNotReady  int
}

func (c *deliverGroupCounters) record(outcome string) {
	switch outcome {
	case "already_succeeded":
		c.alreadySucceeded++
	case "forbidden":
		c.forbiddenCount++
	case "skipped_not_ready":
		c.skippedNotReady++
	case "succeeded", "not_applied", "unknown", "error":
		c.attempted++
	}
}

// DeliverGroup runs one delivery action across eligible ready units of a group
// in topological merge order. Caller idempotency keys are reserved and verified
// before target dispatch; identical replays return the exact original report
// without invoking targets again, while reusing the key for a different action
// fails closed. Already-succeeded units are skipped without duplicate calls;
// blocked or waiting units are skipped so independent units can proceed; any
// unknown or in-progress delivery halts the batch immediately so reconciliation
// runs before continuing.
func (s *DeliveryGroupService) DeliverGroup(ctx context.Context, in DeliverDeliveryGroupInput) (DeliverDeliveryGroupReport, error) {
	if err := validateDeliverGroupInput(in); err != nil {
		return DeliverDeliveryGroupReport{}, err
	}
	opPath, opHash := deliverGroupOpReceiptKey(in)
	if replayed, found, replayErr := s.lookupDeliverGroupReceipt(ctx, in.IdempotencyKey, opPath, opHash); found || replayErr != nil {
		return replayed, replayErr
	}
	initial, err := s.store.DeliveryGroupDetail(ctx, in.GroupID)
	if err != nil {
		return DeliverDeliveryGroupReport{}, err
	}
	if err := validateGroupOperable(initial); err != nil {
		return DeliverDeliveryGroupReport{}, err
	}
	if preErr := s.validateDeliverGroupPreconditions(initial, in.Action); preErr != nil {
		return DeliverDeliveryGroupReport{}, preErr
	}

	replay, token, err := s.store.ReserveDeliveryGroupOperation(ctx, in.IdempotencyKey, opPath, opHash)
	if err != nil {
		return DeliverDeliveryGroupReport{}, err
	}
	if replay != nil {
		return decodeDeliverGroupResult(*replay)
	}
	opRec := store.DeliveryGroupOperationReceipt{Key: in.IdempotencyKey, Path: opPath, Hash: opHash, Token: token}
	return s.deliverGroupUnits(ctx, in, initial, opRec)
}

func (s *DeliveryGroupService) validateDeliverGroupPreconditions(initial domain.DeliveryGroupDetail, action domain.DeliveryAction) error {
	for _, u := range initial.Units {
		existing, found := findUnitDeliveryForAction(u, action)
		if !found {
			continue
		}
		if existing.State == domain.RevisionDeliveryStateUnknown {
			return &DeliveryUnitUncertainError{Delivery: existing, Reason: existing.UnknownReason}
		}
		if existing.State == domain.RevisionDeliveryStateInProgress {
			return domain.Conflict("delivery action is already in progress for this delivery unit")
		}
	}
	if len(initial.Units) > 0 && allUnitsForbidden(initial.Units, action) {
		return &domain.Error{
			Code:    "forbidden",
			Message: "delivery action is disallowed by current effective policy for this delivery group",
		}
	}
	if s.target == nil {
		return domain.Conflict("external delivery is disabled in local-only mode")
	}
	return nil
}

func allUnitsForbidden(units []domain.DeliveryUnitDetail, action domain.DeliveryAction) bool {
	for _, u := range units {
		if u.Permissions.Effective.Allows(action) {
			return false
		}
	}
	return true
}

func validateDeliverGroupInput(in DeliverDeliveryGroupInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.IdempotencyKey) {
		return domain.Invalid("canonical group and idempotency UUIDs required")
	}
	if !domain.ValidDeliveryAction(in.Action) {
		return domain.Invalid("unsupported delivery action")
	}
	return nil
}

func (s *DeliveryGroupService) deliverGroupUnits(
	ctx context.Context,
	in DeliverDeliveryGroupInput,
	initial domain.DeliveryGroupDetail,
	opRec store.DeliveryGroupOperationReceipt,
) (DeliverDeliveryGroupReport, error) {
	outcomes := make([]DeliverDeliveryUnitOutcome, 0, len(initial.Units))
	lastKnown := initial
	var counts deliverGroupCounters
	keepReservation := false
	defer func() {
		if !keepReservation {
			s.releaseOpReceipt(opRec)
		}
	}()

	for _, initUnit := range initial.Units {
		curDetail, err := s.store.DeliveryGroupDetail(ctx, in.GroupID)
		if err != nil {
			if len(outcomes) > 0 {
				keepReservation = true
				return s.finishDeliverGroupBatch(in, lastKnown, outcomes, opRec, err)
			}
			return DeliverDeliveryGroupReport{}, err
		}
		lastKnown = curDetail
		u, ok := findUnitDetail(curDetail, initUnit.Unit.ID)
		if !ok {
			notFoundErr := &domain.Error{Code: "not_found", Message: "delivery unit not found"}
			if len(outcomes) > 0 {
				keepReservation = true
				return s.finishDeliverGroupBatch(in, lastKnown, outcomes, opRec, notFoundErr)
			}
			return DeliverDeliveryGroupReport{}, notFoundErr
		}
		// Keep the top-level reservation intact once any unit step starts so a
		// receipt persistence failure can never drop duplicate-dispatch protection.
		keepReservation = true
		step, stopErr := s.deliverGroupUnitStep(ctx, in, u)
		outcomes = append(outcomes, step)
		counts.record(step.Outcome)
		if stopErr != nil {
			return s.finishDeliverGroupBatch(in, lastKnown, outcomes, opRec, stopErr)
		}
	}

	var finalErr error
	if counts.attempted == 0 && counts.alreadySucceeded == 0 && counts.forbiddenCount > 0 && counts.skippedNotReady == 0 {
		finalErr = &domain.Error{
			Code:    "forbidden",
			Message: "delivery action is disallowed by current effective policy for this delivery group",
		}
	}
	keepReservation = true
	return s.finishDeliverGroupBatch(in, lastKnown, outcomes, opRec, finalErr)
}

func (s *DeliveryGroupService) finishDeliverGroupBatch(
	in DeliverDeliveryGroupInput,
	lastKnown domain.DeliveryGroupDetail,
	outcomes []DeliverDeliveryUnitOutcome,
	opRec store.DeliveryGroupOperationReceipt,
	callErr error,
) (DeliverDeliveryGroupReport, error) {
	report := s.buildResilientDeliverGroupReport(in.Actor, in.GroupID, lastKnown, outcomes)
	if persistErr := s.persistDeliverGroupReceipt(opRec, report, callErr); persistErr != nil {
		wrapped := fmt.Errorf("persist delivery group receipt: %w", persistErr)
		if callErr != nil {
			return report, errors.Join(callErr, wrapped)
		}
		return report, wrapped
	}
	return report, callErr
}

// buildResilientDeliverGroupReport reloads live group detail using a bounded
// independent context so caller cancellation during target I/O never produces
// an empty group payload; if reloading still fails (e.g. closed store), it
// preserves the last known group snapshot patched with recorded step outcomes.
func (s *DeliveryGroupService) buildResilientDeliverGroupReport(
	actor, groupID string,
	fallback domain.DeliveryGroupDetail,
	outcomes []DeliverDeliveryUnitOutcome,
) DeliverDeliveryGroupReport {
	reloadCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	finalDetail, err := s.store.DeliveryGroupDetail(reloadCtx, groupID)
	if err != nil {
		return DeliverDeliveryGroupReport{
			Group: patchFallbackGroupDetail(fallback, outcomes),
			Units: outcomes,
		}
	}
	return DeliverDeliveryGroupReport{
		Group: s.enrichGroupWithLiveGit(reloadCtx, actor, finalDetail),
		Units: outcomes,
	}
}

func patchFallbackGroupDetail(base domain.DeliveryGroupDetail, outcomes []DeliverDeliveryUnitOutcome) domain.DeliveryGroupDetail {
	patched := base
	units := make([]domain.DeliveryUnitDetail, len(base.Units))
	copy(units, base.Units)
	byUnit := make(map[string]DeliverDeliveryUnitOutcome, len(outcomes))
	hasUnknown := false
	for _, o := range outcomes {
		byUnit[o.UnitID] = o
		if o.Outcome == "unknown" || (o.Delivery != nil && o.Delivery.State == domain.RevisionDeliveryStateUnknown) {
			hasUnknown = true
		}
	}
	for i := range units {
		o, ok := byUnit[units[i].Unit.ID]
		if !ok || o.Delivery == nil {
			continue
		}
		d := *o.Delivery
		if d.Recovery == nil {
			d.Recovery = domain.BuildDeliveryUnitRecoveryGuide(d)
		}
		units[i].Deliveries = append(append([]domain.DeliveryUnitDelivery{}, units[i].Deliveries...), d)
	}
	patched.Units = units
	if hasUnknown {
		patched.Status = domain.DeliveryGroupStatusUnknown
	}
	return patched
}

func (s *DeliveryGroupService) deliverGroupUnitStep(
	ctx context.Context,
	in DeliverDeliveryGroupInput,
	u domain.DeliveryUnitDetail,
) (DeliverDeliveryUnitOutcome, error) {
	if existing, found := findUnitDeliveryForAction(u, in.Action); found {
		switch existing.State {
		case domain.RevisionDeliveryStateSucceeded:
			cp := existing
			return DeliverDeliveryUnitOutcome{
				UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "already_succeeded", Delivery: &cp,
			}, nil
		case domain.RevisionDeliveryStateUnknown:
			cp := existing
			return DeliverDeliveryUnitOutcome{
				UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "unknown", Delivery: &cp,
				ErrorCode: "conflict", ErrorMessage: "delivery unit outcome is unknown and requires reconciliation before continuing",
			}, &DeliveryUnitUncertainError{Delivery: cp, Reason: cp.UnknownReason}
		case domain.RevisionDeliveryStateInProgress:
			cp := existing
			return DeliverDeliveryUnitOutcome{
				UnitID: u.Unit.ID, UnitKey: u.Unit.UnitKey, Outcome: "in_progress", Delivery: &cp,
				ErrorCode: "conflict", ErrorMessage: "delivery action is already in progress for this delivery unit",
			}, domain.Conflict("delivery action is already in progress for this delivery unit")
		}
	}
	if u.ReadinessState != domain.DeliveryUnitReadinessReady {
		return DeliverDeliveryUnitOutcome{
			UnitID:          u.Unit.ID,
			UnitKey:         u.Unit.UnitKey,
			Outcome:         "skipped_not_ready",
			BlockingReasons: append([]string{}, u.BlockingReasons...),
		}, nil
	}
	if !u.Permissions.Effective.Allows(in.Action) {
		return DeliverDeliveryUnitOutcome{
			UnitID:       u.Unit.ID,
			UnitKey:      u.Unit.UnitKey,
			Outcome:      "forbidden",
			ErrorCode:    "forbidden",
			ErrorMessage: "delivery action is disallowed by current effective policy for this delivery unit",
		}, nil
	}
	if s.target == nil {
		return DeliverDeliveryUnitOutcome{
			UnitID:       u.Unit.ID,
			UnitKey:      u.Unit.UnitKey,
			Outcome:      "error",
			ErrorCode:    "conflict",
			ErrorMessage: "external delivery is disabled in local-only mode",
		}, domain.Conflict("external delivery is disabled in local-only mode")
	}

	unitKey := deriveUnitIdempotencyKey(in.IdempotencyKey, "deliver-"+string(in.Action), u.Unit.ID)
	delivery, err := s.DeliverUnit(ctx, DeliverDeliveryUnitInput{
		Actor:             in.Actor,
		GroupID:           in.GroupID,
		UnitID:            u.Unit.ID,
		IdempotencyKey:    unitKey,
		Action:            in.Action,
		BaseRevision:      u.Unit.BaseRevision,
		AssembledRevision: u.Unit.AssembledRevision,
	})
	return classifyDeliverUnitStepResult(u.Unit, delivery, err)
}

func classifyDeliverUnitStepResult(u domain.DeliveryUnit, delivery domain.DeliveryUnitDelivery, err error) (DeliverDeliveryUnitOutcome, error) {
	var uncertain *DeliveryUnitUncertainError
	if errors.As(err, &uncertain) || delivery.State == domain.RevisionDeliveryStateUnknown {
		cp := delivery
		if uncertain == nil {
			uncertain = &DeliveryUnitUncertainError{Delivery: cp, Reason: cp.UnknownReason}
		}
		return DeliverDeliveryUnitOutcome{
			UnitID: u.ID, UnitKey: u.UnitKey, Outcome: "unknown", Delivery: &cp,
			ErrorCode: "unknown", ErrorMessage: uncertain.Error(),
		}, uncertain
	}
	var notApplied *DeliveryNotAppliedError
	if errors.As(err, &notApplied) || delivery.State == domain.RevisionDeliveryStateNotApplied {
		cp := delivery
		msg := cp.FailureReason
		if notApplied != nil {
			msg = notApplied.Error()
		}
		return DeliverDeliveryUnitOutcome{
			UnitID: u.ID, UnitKey: u.UnitKey, Outcome: "not_applied", Delivery: &cp,
			ErrorCode: "not_applied", ErrorMessage: msg,
		}, nil
	}
	if err == nil && delivery.State == domain.RevisionDeliveryStateSucceeded {
		cp := delivery
		return DeliverDeliveryUnitOutcome{
			UnitID: u.ID, UnitKey: u.UnitKey, Outcome: "succeeded", Delivery: &cp,
		}, nil
	}
	if err == nil {
		err = deliveryOutcomeError(delivery)
	}
	return DeliverDeliveryUnitOutcome{
		UnitID: u.ID, UnitKey: u.UnitKey, Outcome: "error",
		ErrorCode: domainErrorCode(err), ErrorMessage: err.Error(),
	}, nil
}

// ResolveDelivery records an owner's explicit manual reconciliation of an
// unknown unit delivery outcome.
func (s *DeliveryGroupService) ResolveDelivery(ctx context.Context, in ResolveDeliveryUnitInput) (domain.DeliveryUnitDelivery, error) {
	res, err := s.store.ResolveDeliveryUnitDelivery(ctx, in.GroupID, in.UnitID, in.DeliveryID, in.IdempotencyKey, store.ResolveDeliveryUnitDeliveryInput{
		Actor:           in.Actor,
		ExpectedVersion: in.ExpectedVersion,
		Resolution:      in.Resolution,
		Reason:          in.Reason,
		ExternalRef:     in.ExternalRef,
	})
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	var out domain.DeliveryUnitDelivery
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	return out, nil
}

// ReconcileDelivery inspects one unknown unit delivery read-only via the
// configured DeliveryUnitTargetInspector and resolves it only when the target
// proves applied or not_applied; indeterminate outcomes stay fenced in unknown.
func (s *DeliveryGroupService) ReconcileDelivery(ctx context.Context, in ReconcileDeliveryUnitInput) (domain.DeliveryUnitDelivery, error) {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.UnitID) || !validCanonicalUUID(in.DeliveryID) || !validCanonicalUUID(in.IdempotencyKey) {
		return domain.DeliveryUnitDelivery{}, domain.Invalid("canonical group, unit, delivery, and idempotency UUIDs required")
	}
	if s.inspector == nil {
		return domain.DeliveryUnitDelivery{}, domain.Conflict("delivery reconciliation inspector is unavailable; use owner ResolveDelivery")
	}
	detail, err := s.store.DeliveryUnitDeliveryDetail(ctx, in.GroupID, in.UnitID, in.DeliveryID)
	if err != nil {
		return domain.DeliveryUnitDelivery{}, err
	}
	d := detail.Delivery
	if d.State != domain.RevisionDeliveryStateUnknown {
		return domain.DeliveryUnitDelivery{}, domain.Conflict("only unknown unit deliveries can be reconciled")
	}
	lookupRes, err := s.inspector.InspectUnitDelivery(ctx, DeliveryUnitLookupRequest{
		DeliveryID:        d.ID,
		ProjectID:         d.ProjectID,
		GroupID:           d.GroupID,
		UnitID:            d.UnitID,
		UnitKey:           d.UnitKey,
		Action:            d.Action,
		TargetBranch:      d.TargetBranch,
		DeliveryBranch:    d.DeliveryBranch,
		BaseRevision:      d.BaseRevision,
		AssembledRevision: d.AssembledRevision,
	})
	if err != nil {
		return d, &DeliveryUnitUncertainError{Delivery: d, Reason: "reconciliation_inspection_failed"}
	}
	switch lookupRes.Status {
	case DeliveryUnitLookupConfirmedApplied:
		reason := sanitizeDeliveryText(lookupRes.Reason, 1024)
		if reason == "" {
			reason = "confirmed existing delivery on target during read-only reconciliation"
		}
		return s.ResolveDelivery(ctx, ResolveDeliveryUnitInput{
			Actor:           in.Actor,
			GroupID:         in.GroupID,
			UnitID:          in.UnitID,
			DeliveryID:      in.DeliveryID,
			IdempotencyKey:  in.IdempotencyKey,
			ExpectedVersion: d.Version,
			Resolution:      domain.RevisionDeliveryResolveConfirmSucceeded,
			Reason:          reason,
			ExternalRef:     sanitizeDeliveryRef(lookupRes.ExternalRef),
		})
	case DeliveryUnitLookupConfirmedNotApplied:
		reason := sanitizeDeliveryText(lookupRes.Reason, 1024)
		if reason == "" {
			reason = "confirmed absent on target during read-only reconciliation"
		}
		return s.ResolveDelivery(ctx, ResolveDeliveryUnitInput{
			Actor:           in.Actor,
			GroupID:         in.GroupID,
			UnitID:          in.UnitID,
			DeliveryID:      in.DeliveryID,
			IdempotencyKey:  in.IdempotencyKey,
			ExpectedVersion: d.Version,
			Resolution:      domain.RevisionDeliveryResolveConfirmNotApplied,
			Reason:          reason,
		})
	default:
		return d, &DeliveryUnitUncertainError{Delivery: d, Reason: "reconciliation_indeterminate"}
	}
}

// ReconcileGroup inspects and reconciles all unknown unit deliveries across a
// delivery group using the configured DeliveryUnitTargetInspector.
func (s *DeliveryGroupService) ReconcileGroup(ctx context.Context, in ReconcileDeliveryGroupInput) (ReconcileDeliveryGroupReport, error) {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return ReconcileDeliveryGroupReport{}, err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.IdempotencyKey) {
		return ReconcileDeliveryGroupReport{}, domain.Invalid("canonical group and idempotency UUIDs required")
	}
	if s.inspector == nil {
		return ReconcileDeliveryGroupReport{}, domain.Conflict("delivery reconciliation inspector is unavailable; use owner ResolveDelivery")
	}
	detail, err := s.store.DeliveryGroupDetail(ctx, in.GroupID)
	if err != nil {
		return ReconcileDeliveryGroupReport{}, err
	}
	results := []ReconcileDeliveryOutcome{}
	var firstErr error
	for _, u := range detail.Units {
		for _, d := range u.Deliveries {
			if d.State != domain.RevisionDeliveryStateUnknown {
				continue
			}
			key := deriveUnitIdempotencyKey(in.IdempotencyKey, "reconcile", d.ID)
			resolved, recErr := s.ReconcileDelivery(ctx, ReconcileDeliveryUnitInput{
				Actor:          in.Actor,
				GroupID:        in.GroupID,
				UnitID:         u.Unit.ID,
				DeliveryID:     d.ID,
				IdempotencyKey: key,
			})
			outcome := ReconcileDeliveryOutcome{
				UnitID:     u.Unit.ID,
				UnitKey:    u.Unit.UnitKey,
				DeliveryID: d.ID,
				Status:     resolved.State,
				Delivery:   resolved,
			}
			if recErr != nil {
				outcome.Status = domain.RevisionDeliveryStateUnknown
				outcome.Reason = recErr.Error()
				if firstErr == nil {
					firstErr = recErr
				}
			}
			results = append(results, outcome)
		}
	}
	finalDetail, err := s.store.DeliveryGroupDetail(ctx, in.GroupID)
	if err != nil {
		return ReconcileDeliveryGroupReport{}, err
	}
	return ReconcileDeliveryGroupReport{
		Group:      s.enrichGroupWithLiveGit(ctx, in.Actor, finalDetail),
		Reconciled: results,
	}, firstErr
}

func prepareUnitOpReceiptKey(in PrepareDeliveryUnitInput) (string, string) {
	path := "/acp/v1/delivery-groups/" + in.GroupID + "/units/" + in.UnitID + "/prepare"
	hash := store.HashDeliveryGroupPayload(struct {
		GroupID          string `json:"group_id"`
		UnitID           string `json:"unit_id"`
		ExpectedVersion  int64  `json:"expected_version"`
		ResolvedRevision string `json:"resolved_revision,omitempty"`
	}{
		GroupID:          in.GroupID,
		UnitID:           in.UnitID,
		ExpectedVersion:  in.ExpectedVersion,
		ResolvedRevision: in.ResolvedRevision,
	})
	return path, hash
}

func prepareGroupOpReceiptKey(in PrepareDeliveryGroupInput) (string, string) {
	path := "/acp/v1/delivery-groups/" + in.GroupID + "/prepare"
	hash := store.HashDeliveryGroupPayload(struct {
		GroupID string `json:"group_id"`
	}{GroupID: in.GroupID})
	return path, hash
}

func verifyUnitOpReceiptKey(in VerifyDeliveryUnitInput) (string, string) {
	path := "/acp/v1/delivery-groups/" + in.GroupID + "/units/" + in.UnitID + "/verify"
	hash := store.HashDeliveryGroupPayload(struct {
		GroupID         string `json:"group_id"`
		UnitID          string `json:"unit_id"`
		ExpectedVersion int64  `json:"expected_version"`
	}{
		GroupID:         in.GroupID,
		UnitID:          in.UnitID,
		ExpectedVersion: in.ExpectedVersion,
	})
	return path, hash
}

func deliverGroupOpReceiptKey(in DeliverDeliveryGroupInput) (string, string) {
	path := "/acp/v1/delivery-groups/" + in.GroupID + "/deliver"
	hash := store.HashDeliveryGroupPayload(struct {
		GroupID string                `json:"group_id"`
		Action  domain.DeliveryAction `json:"action"`
	}{GroupID: in.GroupID, Action: in.Action})
	return path, hash
}

type deliverGroupReceiptPayload struct {
	Report            DeliverDeliveryGroupReport   `json:"report"`
	Interrupted       bool                         `json:"interrupted,omitempty"`
	ErrorCode         string                       `json:"error_code,omitempty"`
	ErrorMessage      string                       `json:"error_message,omitempty"`
	UncertainDelivery *domain.DeliveryUnitDelivery `json:"uncertain_delivery,omitempty"`
	UncertainReason   string                       `json:"uncertain_reason,omitempty"`
}

func (s *DeliveryGroupService) releaseOpReceipt(rec store.DeliveryGroupOperationReceipt) {
	relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.store.ReleaseDeliveryGroupOperation(relCtx, rec)
}

func (s *DeliveryGroupService) suspendOpReceipt(rec store.DeliveryGroupOperationReceipt, checkpoint []byte) {
	suspCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.store.SuspendDeliveryGroupOperation(suspCtx, rec, checkpoint)
}

func (s *DeliveryGroupService) lookupUnitDetailReceipt(ctx context.Context, key, path, hash string) (domain.DeliveryUnitDetail, bool, error) {
	res, found, err := s.store.LookupDeliveryGroupOperationReceipt(ctx, key, path, hash)
	if err != nil || !found {
		return domain.DeliveryUnitDetail{}, false, err
	}
	u, err := decodeUnitDetailResult(res)
	return u, true, err
}

func decodeUnitDetailResult(res store.Result) (domain.DeliveryUnitDetail, error) {
	var out domain.DeliveryUnitDetail
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return domain.DeliveryUnitDetail{}, err
	}
	return out, nil
}

func (s *DeliveryGroupService) lookupPrepareGroupReceipt(ctx context.Context, key, path, hash string) (PrepareDeliveryGroupReport, bool, error) {
	res, found, err := s.store.LookupDeliveryGroupOperationReceipt(ctx, key, path, hash)
	if err != nil || !found {
		return PrepareDeliveryGroupReport{}, false, err
	}
	rep, err := decodePrepareGroupResult(res)
	return rep, true, err
}

func decodePrepareGroupResult(res store.Result) (PrepareDeliveryGroupReport, error) {
	var out PrepareDeliveryGroupReport
	if err := json.Unmarshal(res.Body, &out); err != nil {
		return PrepareDeliveryGroupReport{}, err
	}
	return out, nil
}

func (s *DeliveryGroupService) lookupDeliverGroupReceipt(ctx context.Context, key, path, hash string) (DeliverDeliveryGroupReport, bool, error) {
	res, found, err := s.store.LookupDeliveryGroupOperationReceipt(ctx, key, path, hash)
	if err != nil {
		return DeliverDeliveryGroupReport{}, false, err
	}
	if !found {
		return DeliverDeliveryGroupReport{}, false, nil
	}
	rep, decErr := decodeDeliverGroupResult(res)
	return rep, true, decErr
}

func decodeDeliverGroupResult(res store.Result) (DeliverDeliveryGroupReport, error) {
	var saved deliverGroupReceiptPayload
	if err := json.Unmarshal(res.Body, &saved); err != nil {
		return DeliverDeliveryGroupReport{}, err
	}
	if saved.Interrupted {
		msg := saved.ErrorMessage
		if msg == "" {
			msg = "delivery group operation interrupted by daemon restart; inspect group state and reconcile before starting a new operation"
		}
		return DeliverDeliveryGroupReport{}, domain.Conflict(msg)
	}
	if saved.UncertainDelivery != nil {
		reason := saved.UncertainReason
		if reason == "" {
			reason = saved.UncertainDelivery.UnknownReason
		}
		return saved.Report, &DeliveryUnitUncertainError{
			Delivery: *saved.UncertainDelivery,
			Reason:   reason,
		}
	}
	if saved.ErrorCode != "" {
		return saved.Report, &domain.Error{Code: saved.ErrorCode, Message: saved.ErrorMessage}
	}
	return saved.Report, nil
}

func (s *DeliveryGroupService) persistDeliverGroupReceipt(opRec store.DeliveryGroupOperationReceipt, report DeliverDeliveryGroupReport, callErr error) error {
	payload := deliverGroupReceiptPayload{Report: report}
	status := 200
	if callErr != nil {
		var uncertain *DeliveryUnitUncertainError
		var dErr *domain.Error
		switch {
		case errors.As(callErr, &uncertain):
			cp := uncertain.Delivery
			payload.UncertainDelivery = &cp
			payload.UncertainReason = uncertain.Reason
		case errors.As(callErr, &dErr):
			payload.ErrorCode = dErr.Code
			payload.ErrorMessage = dErr.Message
			status = 409
			if dErr.Code == "forbidden" {
				status = 403
			}
		default:
			payload.ErrorCode = "conflict"
			payload.ErrorMessage = callErr.Error()
			status = 409
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.store.CompleteDeliveryGroupOperation(persistCtx, opRec, status, body)
}

func (s *DeliveryGroupService) recordUnitTargetOutcome(
	claimed store.ClaimedDeliveryUnitDelivery,
	receipt DeliveryTargetReceipt,
	callErr error,
) (domain.DeliveryUnitDelivery, error) {
	if callErr == nil {
		updated, finErr := s.finishUnitPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:          domain.RevisionDeliveryStateSucceeded,
			ExternalRef:    sanitizeDeliveryRef(receipt.ExternalRef),
			OutcomeSummary: sanitizeDeliveryText(receipt.Summary, 1024),
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, nil
	}
	var notApplied *DeliveryNotAppliedError
	if errors.As(callErr, &notApplied) {
		updated, finErr := s.finishUnitPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
			State:         domain.RevisionDeliveryStateNotApplied,
			FailureReason: sanitizeDeliveryText(notApplied.Error(), 512),
		})
		if finErr != nil {
			return claimed.Delivery, finErr
		}
		return updated, notApplied
	}
	unknownReason := classifyDeliveryUnknownReason(callErr)
	updated, finErr := s.finishUnitPersist(claimed.Delivery.ID, claimed.Attempt.ID, store.FinishRevisionDeliveryInput{
		State:         domain.RevisionDeliveryStateUnknown,
		UnknownReason: unknownReason,
	})
	if finErr != nil {
		return claimed.Delivery, finErr
	}
	return updated, &DeliveryUnitUncertainError{
		Delivery: updated,
		Reason:   unknownReason,
	}
}

func (s *DeliveryGroupService) finishUnitPersist(deliveryID, attemptID string, in store.FinishRevisionDeliveryInput) (domain.DeliveryUnitDelivery, error) {
	persistCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.store.FinishDeliveryUnitAction(persistCtx, deliveryID, attemptID, in)
}

func validatePrepareUnitInput(in PrepareDeliveryUnitInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.UnitID) || !validCanonicalUUID(in.IdempotencyKey) {
		return domain.Invalid("canonical group, unit, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	return nil
}

func validateVerifyUnitInput(in VerifyDeliveryUnitInput) error {
	if err := domain.AuthorizeDeliveryGroupActor(in.Actor); err != nil {
		return err
	}
	if !validCanonicalUUID(in.GroupID) || !validCanonicalUUID(in.UnitID) || !validCanonicalUUID(in.IdempotencyKey) {
		return domain.Invalid("canonical group, unit, and idempotency UUIDs required")
	}
	if in.ExpectedVersion < 1 {
		return domain.Invalid("positive expected_version required")
	}
	return nil
}

func validateGroupOperable(detail domain.DeliveryGroupDetail) error {
	if detail.Group.DecisionState == domain.DeliveryGroupDecisionAwaiting {
		return domain.Conflict("auto delivery group requires an explained grouping decision before preparation or delivery")
	}
	if !detail.ModeAllowedNow {
		return domain.Conflict("delivery group mode is disallowed by current project grouping policy")
	}
	return nil
}

func validateUnitReadyForPreparation(sources store.DeliveryUnitSources) error {
	if err := validateGroupOperable(sources.GroupDetail); err != nil {
		return err
	}
	if state := activeOrFinalDeliveryState(sources.UnitDetail.Deliveries); state != "" {
		return domain.Conflict("cannot re-assemble delivery unit with " + state + " delivery")
	}
	if isUnreadyForAssembly(sources.UnitDetail.ReadinessState) {
		msg := "delivery unit is not ready for preparation (" + sources.UnitDetail.ReadinessState + ")"
		if len(sources.UnitDetail.BlockingReasons) > 0 {
			msg += ": " + strings.Join(sources.UnitDetail.BlockingReasons, "; ")
		}
		return domain.Conflict(msg)
	}
	return nil
}

func validateConflictResolutionPreconditions(sources store.DeliveryUnitSources, resolvedRevision string) (string, error) {
	if resolvedRevision == "" {
		return "", nil
	}
	u := sources.UnitDetail.Unit
	if u.AssemblyState != domain.DeliveryUnitAssemblyConflict || u.BaseRevision == "" {
		return "", domain.Conflict("resolved_revision is only allowed for a delivery unit in conflict state")
	}
	if len(sources.UnitDetail.Members) == 0 || len(sources.UnitDetail.Members) != len(sources.Members) {
		return "", domain.Conflict("delivery unit member composition does not match recorded conflict")
	}
	srcByReq := make(map[string]store.DeliveryUnitMemberSource, len(sources.Members))
	for _, m := range sources.Members {
		srcByReq[m.RequestID] = m
	}
	for _, recorded := range sources.UnitDetail.Members {
		live, ok := srcByReq[recorded.RequestID]
		if !ok || recorded.SourceBaseRevision == "" || recorded.SourceVerifiedRevision == "" {
			return "", domain.Conflict("recorded conflict provenance is incomplete for member " + recorded.RequestID)
		}
		if live.Workspace.BaseRevision != recorded.SourceBaseRevision || live.VerifiedRevision != recorded.SourceVerifiedRevision {
			return "", domain.Conflict("member " + recorded.RequestID + " provenance changed since conflict was recorded")
		}
	}
	return u.BaseRevision, nil
}

func expectedPreviousUnitRevision(u domain.DeliveryUnit, deliveryBranch string) (string, error) {
	if u.AssemblyState != domain.DeliveryUnitAssemblyAssembled {
		return "", nil
	}
	if u.DeliveryBranch != "" && u.DeliveryBranch != deliveryBranch {
		return "", domain.Conflict("recorded delivery branch name mismatch")
	}
	if u.AssembledRevision == "" {
		return "", domain.Conflict("assembled delivery unit is missing recorded assembled_revision")
	}
	return u.AssembledRevision, nil
}

func isUnreadyForAssembly(readiness string) bool {
	switch readiness {
	case domain.DeliveryUnitReadinessBlockedMember,
		domain.DeliveryUnitReadinessWaitingMembers,
		domain.DeliveryUnitReadinessBlockedDependency,
		domain.DeliveryUnitReadinessWaitingDependency:
		return true
	default:
		return false
	}
}

func activeOrFinalDeliveryState(deliveries []domain.DeliveryUnitDelivery) string {
	for _, d := range deliveries {
		switch d.State {
		case domain.RevisionDeliveryStateInProgress, domain.RevisionDeliveryStateUnknown, domain.RevisionDeliveryStateSucceeded:
			return d.State
		}
	}
	return ""
}

func findUnitDetail(detail domain.DeliveryGroupDetail, unitID string) (domain.DeliveryUnitDetail, bool) {
	for _, u := range detail.Units {
		if u.Unit.ID == unitID {
			return u, true
		}
	}
	return domain.DeliveryUnitDetail{}, false
}

func findUnitDeliveryForAction(u domain.DeliveryUnitDetail, action domain.DeliveryAction) (domain.DeliveryUnitDelivery, bool) {
	for _, d := range u.Deliveries {
		if d.Action != action {
			continue
		}
		switch d.State {
		case domain.RevisionDeliveryStateInProgress, domain.RevisionDeliveryStateUnknown:
			return d, true
		case domain.RevisionDeliveryStateSucceeded:
			if d.BaseRevision == u.Unit.BaseRevision && d.AssembledRevision == u.Unit.AssembledRevision {
				return d, true
			}
		}
	}
	return domain.DeliveryUnitDelivery{}, false
}

func readyWorktreeDeliveryMembers(members []store.DeliveryUnitMemberSource) []worktree.DeliverySourceMember {
	out := make([]worktree.DeliverySourceMember, 0, len(members))
	for _, m := range members {
		if !m.HasWorkspace || m.Workspace.State != store.RequestWorkspaceReady {
			continue
		}
		out = append(out, worktree.DeliverySourceMember{
			RequestID:        m.RequestID,
			Workspace:        m.Workspace,
			VerifiedRevision: m.VerifiedRevision,
			Cards:            m.Cards,
		})
	}
	return out
}

func toWorktreeDeliveryMembers(members []store.DeliveryUnitMemberSource) ([]worktree.DeliverySourceMember, error) {
	if len(members) == 0 {
		return nil, domain.Conflict("delivery unit has no members")
	}
	out := make([]worktree.DeliverySourceMember, 0, len(members))
	for _, m := range members {
		if !m.HasWorkspace || m.Workspace.State != store.RequestWorkspaceReady {
			return nil, domain.Conflict("member request " + m.RequestID + " workspace is not ready")
		}
		if m.VerifiedRevision == "" {
			return nil, domain.Conflict("member request " + m.RequestID + " has no verified revision")
		}
		out = append(out, worktree.DeliverySourceMember{
			RequestID:        m.RequestID,
			Workspace:        m.Workspace,
			VerifiedRevision: m.VerifiedRevision,
			Cards:            m.Cards,
		})
	}
	return out, nil
}

func toWorktreeDeliveryPrerequisites(prereqs []store.DeliveryUnitPrerequisiteSource) ([]worktree.DeliveryUnitPrerequisiteRef, error) {
	if len(prereqs) == 0 {
		return nil, nil
	}
	out := make([]worktree.DeliveryUnitPrerequisiteRef, 0, len(prereqs))
	for _, p := range prereqs {
		wtMembers, err := toWorktreeDeliveryMembers(p.Members)
		if err != nil {
			return nil, err
		}
		out = append(out, worktree.DeliveryUnitPrerequisiteRef{
			UnitID:            p.Unit.ID,
			DeliveryBranch:    p.Unit.DeliveryBranch,
			BaseRevision:      p.Unit.BaseRevision,
			AssembledRevision: p.Unit.AssembledRevision,
			Members:           wtMembers,
		})
	}
	return out, nil
}

func buildUnitTargetRequest(
	group domain.DeliveryGroup,
	claimed store.ClaimedDeliveryUnitDelivery,
	groupDetail domain.DeliveryGroupDetail,
) DeliveryUnitTargetRequest {
	u := claimed.UnitDetail.Unit
	memberIDs := make([]string, len(claimed.UnitDetail.Members))
	for i, m := range claimed.UnitDetail.Members {
		memberIDs[i] = m.RequestID
	}
	prereqRefs := make(map[string]string, len(u.DependsOnUnits))
	for _, depID := range u.DependsOnUnits {
		depUnit, ok := findUnitDetail(groupDetail, depID)
		if !ok {
			continue
		}
		if depDel, ok := findUnitDeliveryForAction(depUnit, claimed.Delivery.Action); ok && depDel.ExternalRef != "" {
			prereqRefs[depID] = depDel.ExternalRef
		}
	}
	return DeliveryUnitTargetRequest{
		DeliveryID:          claimed.Delivery.ID,
		AttemptID:           claimed.Attempt.ID,
		ProjectID:           claimed.Delivery.ProjectID,
		GroupID:             claimed.Delivery.GroupID,
		UnitID:              claimed.Delivery.UnitID,
		UnitKey:             claimed.Delivery.UnitKey,
		MergeOrder:          u.MergeOrder,
		DependsOnUnits:      append([]string{}, u.DependsOnUnits...),
		PrerequisiteRefs:    prereqRefs,
		Action:              claimed.Delivery.Action,
		TargetBranch:        claimed.Delivery.TargetBranch,
		DeliveryBranch:      claimed.Delivery.DeliveryBranch,
		BaseRevision:        claimed.Delivery.BaseRevision,
		AssembledRevision:   claimed.Delivery.AssembledRevision,
		AssemblyKind:        u.AssemblyKind,
		MemberRequestIDs:    memberIDs,
		Members:             append([]domain.DeliveryUnitMember{}, claimed.UnitDetail.Members...),
		EffectivePolicy:     claimed.UnitDetail.Permissions.Effective,
		GroupGoal:           group.Goal,
		SelectionKind:       group.SelectionKind,
		ResolvedStrategy:    group.ResolvedStrategy,
		DecisionExplanation: group.DecisionExplanation,
	}
}

func sanitizeVerificationSummary(raw string, passed bool) string {
	s := sanitizeDeliveryText(raw, 1024)
	if s != "" {
		return s
	}
	if passed {
		return "verification checks passed"
	}
	return "verification checks failed"
}

func validCanonicalUUID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil() && u.String() == id
}

func deriveUnitIdempotencyKey(baseKey, scope, targetID string) string {
	sum := sha256.Sum256([]byte(baseKey + "\x00" + scope + "\x00" + targetID))
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func domainErrorCode(err error) string {
	var dErr *domain.Error
	if errors.As(err, &dErr) {
		return dErr.Code
	}
	return "error"
}
