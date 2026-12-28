package worktree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/store"
)

const (
	// DeliveryUnitBranchPrefix isolates locally prepared PR delivery branches
	// from target branches and per-request worktree branches.
	DeliveryUnitBranchPrefix = "artel/delivery/"

	deliveryStagingDirName = ".delivery-staging"
	deliveryVerifyDirName  = ".delivery-verify"
)

// ErrBaseRevisionChanged reports that the live target branch tip moved away
// from the base_revision against which a delivery unit was assembled/verified.
var ErrBaseRevisionChanged = errors.New("target branch base revision changed")

// DeliverySourceMember describes one accepted member request contributing to a
// delivery unit, used to validate live workspace provenance before assembly or
// delivery.
type DeliverySourceMember struct {
	RequestID        string
	Workspace        store.RequestWorkspace
	VerifiedRevision string
	Cards            []domain.VerifiedCard
}

// AssembleDeliveryUnitInput specifies isolated local Git preparation for one
// delivery unit. TargetBranch is read-only and never mutated.
// ExpectedPreviousRevision must match the unit's previously recorded direct
// delivery branch tip (or be empty for first preparation / conflict state where
// no foreign branch may already exist). When ResolvedRevision is supplied,
// ExpectedConflictBase must match the live target branch tip.
type AssembleDeliveryUnitInput struct {
	ProjectRoot              string
	ExpectedRepoCommonDir    string
	TargetBranch             string
	DeliveryBranch           string
	ExpectedPreviousRevision string
	ExpectedConflictBase     string
	Members                  []DeliverySourceMember
	ResolvedRevision         string
	SavePublishIntent        func(prevRev, targetRev string) error
	ClearPublishIntent       func(prevRev, targetRev string) error
	ClearDeleteIntent        func(prevRev string) error
}

// DeliveryUnitPrerequisiteRef describes one transitive prerequisite unit whose
// live delivery branch and contributing member workspaces must remain valid and
// ref-locked throughout dependent unit delivery.
type DeliveryUnitPrerequisiteRef struct {
	UnitID            string
	DeliveryBranch    string
	BaseRevision      string
	AssembledRevision string
	Members           []DeliverySourceMember
}

// AssembleDeliveryUnitResult holds the outcome of local Git preparation.
type AssembleDeliveryUnitResult struct {
	Outcome           domain.DeliveryUnitAssemblyOutcome
	BaseRevision      string
	AssembledRevision string
	DeliveryBranch    string
	HadConflict       bool
	ConflictSummary   string
}

// VerifiedDeliveryUnitGit captures live verified Git state for one assembled
// delivery unit and supports verify-only multi-ref locking.
type VerifiedDeliveryUnitGit struct {
	ProjectRoot       string
	RepoCommonDir     string
	ObjectFormat      string
	TargetBranch      string
	DeliveryBranch    string
	BaseRevision      string
	AssembledRevision string
	Prerequisites     []DeliveryUnitPrerequisiteRef
}

// DeliveryUnitGitStatus reports live read-only Git drift diagnostics for one
// delivery unit against the current target branch and delivery branch tips.
type DeliveryUnitGitStatus struct {
	TargetBranchHead      string
	DeliveryBranchExists  bool
	DeliveryBranchHead    string
	BaseDrifted           bool
	DeliveryBranchMatches bool
}

// DeliveryUnitBranchName derives the deterministic isolated local Git branch
// name for one delivery unit within a group.
func DeliveryUnitBranchName(groupID, unitKey string) (string, error) {
	if !canonicalUUID(groupID) {
		return "", fmt.Errorf("%w: canonical group UUID required", ErrInvalidInput)
	}
	name := DeliveryUnitBranchPrefix + groupID + "/" + unitKey
	if unitKey == "" || !domain.ValidDeliveryBranchName(name) {
		return "", fmt.Errorf("%w: invalid delivery unit branch name", ErrInvalidInput)
	}
	return name, nil
}

// VerifyDeliveryGroupRepoIdentity verifies that projectRoot is a canonical,
// non-symlink Git checkout whose canonical common-dir matches expectedCommonDir
// (when non-empty) and matches every ready member's pinned workspace identity
// and recorded commit objects. Errors wrap ErrRepositoryMismatch/ErrInvalidRepository
// without exposing host filesystem paths.
func (m Manager) VerifyDeliveryGroupRepoIdentity(
	ctx context.Context,
	projectRoot, expectedCommonDir string,
	members []DeliverySourceMember,
) error {
	_, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, members)
	return err
}

func verifyPinnedRepoIdentity(
	ctx context.Context,
	projectRoot, expectedCommonDir string,
	members []DeliverySourceMember,
) (repoIdentity, error) {
	if err := validateProjectRootPath(projectRoot); err != nil {
		return repoIdentity{}, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return repoIdentity{}, err
	}
	if expectedCommonDir != "" {
		if err := local.CheckNoSymlinks(expectedCommonDir); err != nil || repo.commonDir != expectedCommonDir {
			return repoIdentity{}, fmt.Errorf("%w: pinned source repository common-dir mismatch", ErrRepositoryMismatch)
		}
	}
	for _, member := range members {
		if err := verifyMemberRepoIdentity(ctx, projectRoot, expectedCommonDir, repo, member); err != nil {
			return repoIdentity{}, err
		}
	}
	return repo, nil
}

func verifyMemberRepoIdentity(
	ctx context.Context,
	projectRoot, expectedCommonDir string,
	repo repoIdentity,
	member DeliverySourceMember,
) error {
	if member.Workspace.ProjectRoot != "" && member.Workspace.ProjectRoot != projectRoot {
		return fmt.Errorf("%w: member workspace belongs to a different source repository", ErrRepositoryMismatch)
	}
	if member.Workspace.RepoCommonDir != "" {
		if member.Workspace.RepoCommonDir != repo.commonDir || (expectedCommonDir != "" && member.Workspace.RepoCommonDir != expectedCommonDir) {
			return fmt.Errorf("%w: member workspace common-dir does not match pinned source repository", ErrRepositoryMismatch)
		}
	}
	if member.Workspace.BaseRevision != "" {
		ok, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, member.Workspace.BaseRevision, repo.objectFormat)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: pinned source repository is missing member base revision", ErrRepositoryMismatch)
		}
	}
	if member.VerifiedRevision != "" {
		ok, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, member.VerifiedRevision, repo.objectFormat)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: pinned source repository is missing member verified revision", ErrRepositoryMismatch)
		}
	}
	return nil
}

// LookupTargetBranchHead reads the current commit SHA of refs/heads/<branch>
// without mutating repository state.
func (m Manager) LookupTargetBranchHead(ctx context.Context, projectRoot, targetBranch string) (string, error) {
	return m.LookupTargetBranchHeadVerified(ctx, projectRoot, "", targetBranch)
}

// LookupTargetBranchHeadVerified verifies the pinned repository common-dir and
// reads the current commit SHA of refs/heads/<branch> without mutating state.
func (m Manager) LookupTargetBranchHeadVerified(ctx context.Context, projectRoot, expectedCommonDir, targetBranch string) (string, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return "", fmt.Errorf("%w: invalid target branch name", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, nil)
	if err != nil {
		return "", err
	}
	sha, exists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, targetBranch)
	}
	return sha, nil
}

// WithLockedTargetBranchRef resolves the direct refs/heads/<targetBranch> head
// and locks it under Git's own verify-only ref transaction while apply runs,
// then always aborts the transaction without mutating any ref.
func (m Manager) WithLockedTargetBranchRef(ctx context.Context, projectRoot, targetBranch string, apply func(liveTargetHead string) error) error {
	return m.WithLockedTargetBranchRefVerified(ctx, projectRoot, "", targetBranch, nil, apply)
}

// WithLockedTargetBranchRefVerified verifies the pinned source repository
// identity and ready member bindings before resolving and locking the direct
// refs/heads/<targetBranch> head under Git's verify-only ref transaction.
func (m Manager) WithLockedTargetBranchRefVerified(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch string,
	members []DeliverySourceMember,
	apply func(liveTargetHead string) error,
) error {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return fmt.Errorf("%w: invalid target branch name", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, members)
	if err != nil {
		return err
	}
	targetHead, exists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, targetBranch)
	}

	lockCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	cmd := gitCommand(lockCtx, projectRoot, false, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--stdin")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() {
		timer := time.AfterFunc(time.Second, cancel)
		defer timer.Stop()
		_, _ = io.WriteString(in, "abort\n")
		_ = in.Close()
		_ = cmd.Wait()
	}()
	prepareCtx, done := context.WithTimeout(ctx, defaultGitTimeout)
	defer done()
	stop := context.AfterFunc(prepareCtx, cancel)
	defer stop()
	txCmd := fmt.Sprintf("start\noption no-deref\nverify refs/heads/%s %s\nprepare\n", targetBranch, targetHead)
	if _, err = io.WriteString(in, txCmd); err != nil {
		return gitFailure(prepareCtx.Err(), ErrBaseRevisionChanged)
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "start: ok" || !scanner.Scan() || scanner.Text() != "prepare: ok" || !stop() {
		return gitFailure(prepareCtx.Err(), ErrBaseRevisionChanged)
	}
	if err := ensureDirectBranchRef(ctx, projectRoot, targetBranch); err != nil {
		return err
	}
	return apply(targetHead)
}

// ListRevisionChangedFiles returns the sorted unique list of repository-relative
// file paths changed in baseRev..headRev without mutating repository state.
// Both old and new paths are included for renames and copies, and stderr is
// kept strictly separate from machine-readable stdout.
func (m Manager) ListRevisionChangedFiles(ctx context.Context, projectRoot, baseRev, headRev string) ([]string, error) {
	return m.ListRevisionChangedFilesVerified(ctx, projectRoot, "", baseRev, headRev)
}

// ListRevisionChangedFilesVerified verifies the pinned repository common-dir
// and returns the sorted unique list of repository-relative file paths changed
// in baseRev..headRev without mutating repository state.
func (m Manager) ListRevisionChangedFilesVerified(ctx context.Context, projectRoot, expectedCommonDir, baseRev, headRev string) ([]string, error) {
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, nil)
	if err != nil {
		return nil, err
	}
	if !validSHAForFormat(baseRev, repo.objectFormat) || !validSHAForFormat(headRev, repo.objectFormat) {
		return nil, fmt.Errorf("%w: invalid revision for diff", ErrInvalidInput)
	}
	// Use read-only gitRun so stderr warnings never contaminate NUL-delimited stdout.
	out, _, err := gitRun(ctx, defaultGitTimeout, projectRoot, true, "diff", "--name-status", "-z", baseRev+".."+headRev)
	if err != nil {
		return nil, gitFailure(err, fmt.Errorf("%w: cannot inspect changed files", ErrInvalidRepository))
	}
	return parseNameStatusZPaths(out), nil
}

func parseNameStatusZPaths(out []byte) []string {
	tokens := bytes.Split(out, []byte{0})
	files := []string{}
	seen := map[string]bool{}
	addPath := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			files = append(files, p)
		}
	}
	for i := 0; i < len(tokens); {
		if len(tokens[i]) == 0 {
			i++
			continue
		}
		status := string(tokens[i])
		i++
		if i >= len(tokens) {
			break
		}
		if len(status) > 0 && (status[0] == 'R' || status[0] == 'C') {
			addPath(string(tokens[i]))
			i++
			if i < len(tokens) {
				addPath(string(tokens[i]))
				i++
			}
			continue
		}
		addPath(string(tokens[i]))
		i++
	}
	slices.Sort(files)
	return files
}

// ReconcileDeliveryUnitRefIntent reconciles a persisted crash-recovery ref
// transition intent against the live direct Git ref without touching any
// foreign tip or symbolic ref.
func (m Manager) ReconcileDeliveryUnitRefIntent(ctx context.Context, projectRoot string, intent store.DeliveryUnitRefIntent) error {
	return m.ReconcileDeliveryUnitRefIntentVerified(ctx, projectRoot, "", nil, intent)
}

func isManagedDeliveryBranch(branch string) bool {
	return strings.HasPrefix(branch, DeliveryUnitBranchPrefix) ||
		strings.HasPrefix(branch, domain.MergeTrainBranchPrefix)
}

// ReconcileDeliveryUnitRefIntentVerified verifies the pinned source repository
// identity and ready member bindings before reading or reconciling a persisted
// crash-recovery ref transition intent, refusing any ref mutation if the
// repository was replaced or the branch is checked out in a worktree.
func (m Manager) ReconcileDeliveryUnitRefIntentVerified(
	ctx context.Context,
	projectRoot, expectedCommonDir string,
	members []DeliverySourceMember,
	intent store.DeliveryUnitRefIntent,
) error {
	if !isManagedDeliveryBranch(intent.DeliveryBranch) || !domain.ValidDeliveryBranchName(intent.DeliveryBranch) {
		return fmt.Errorf("%w: invalid delivery branch in ref intent", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, members)
	if err != nil {
		return err
	}
	actual, exists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, intent.DeliveryBranch, repo.objectFormat)
	if err != nil {
		return err
	}
	switch intent.Operation {
	case store.DeliveryUnitRefIntentPublish:
		return reconcilePublishIntent(ctx, projectRoot, intent, actual, exists)
	case store.DeliveryUnitRefIntentDelete:
		return reconcileDeleteIntent(ctx, projectRoot, intent, actual, exists)
	default:
		return fmt.Errorf("%w: unsupported ref intent operation %q", ErrInvalidInput, intent.Operation)
	}
}

func reconcilePublishIntent(ctx context.Context, projectRoot string, intent store.DeliveryUnitRefIntent, actual string, exists bool) error {
	if (!exists && intent.PreviousRevision == "") || (exists && intent.PreviousRevision != "" && actual == intent.PreviousRevision) {
		return nil
	}
	if exists && intent.TargetRevision != "" && actual == intent.TargetRevision {
		return rollbackBranchRefErr(ctx, projectRoot, intent.DeliveryBranch, intent.TargetRevision, intent.PreviousRevision, intent.PreviousRevision != "")
	}
	return fmt.Errorf("%w: delivery branch %s tip %q does not match interrupted publish intent", ErrBranchMismatch, intent.DeliveryBranch, actual)
}

func reconcileDeleteIntent(ctx context.Context, projectRoot string, intent store.DeliveryUnitRefIntent, actual string, exists bool) error {
	if !exists {
		return nil
	}
	if intent.PreviousRevision != "" && actual == intent.PreviousRevision {
		if err := deleteBranchRefIfMatch(ctx, projectRoot, intent.DeliveryBranch, intent.PreviousRevision); err != nil {
			return gitFailure(err, fmt.Errorf("%w: cannot remove stale delivery branch %s", ErrBranchCollision, intent.DeliveryBranch))
		}
		return nil
	}
	return fmt.Errorf("%w: delivery branch %s tip %q does not match pending delete intent", ErrBranchMismatch, intent.DeliveryBranch, actual)
}

// InspectDeliveryUnitGit performs read-only inspection of live target and
// delivery branch refs to detect base drift or branch tampering.
func (m Manager) InspectDeliveryUnitGit(ctx context.Context, projectRoot, targetBranch, deliveryBranch, recordedBase, recordedHead string) (DeliveryUnitGitStatus, error) {
	return m.InspectDeliveryUnitGitVerified(ctx, projectRoot, "", targetBranch, deliveryBranch, recordedBase, recordedHead)
}

// InspectDeliveryUnitGitVerified verifies the pinned repository common-dir and
// performs read-only inspection of live target and delivery branch refs.
func (m Manager) InspectDeliveryUnitGitVerified(ctx context.Context, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, recordedBase, recordedHead string) (DeliveryUnitGitStatus, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return DeliveryUnitGitStatus{}, fmt.Errorf("%w: invalid target branch name", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, nil)
	if err != nil {
		return DeliveryUnitGitStatus{}, err
	}
	targetHead, exists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return DeliveryUnitGitStatus{}, err
	}
	if !exists {
		return DeliveryUnitGitStatus{}, fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, targetBranch)
	}
	status := DeliveryUnitGitStatus{
		TargetBranchHead: targetHead,
		BaseDrifted:      recordedBase != "" && targetHead != recordedBase,
	}
	if deliveryBranch != "" && domain.ValidDeliveryBranchName(deliveryBranch) {
		head, ok, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, deliveryBranch, repo.objectFormat)
		if err != nil {
			if errors.Is(err, ErrBranchMismatch) {
				status.DeliveryBranchExists = true
				status.DeliveryBranchMatches = false
				return status, nil
			}
			return DeliveryUnitGitStatus{}, err
		}
		status.DeliveryBranchExists = ok
		status.DeliveryBranchHead = head
		status.DeliveryBranchMatches = ok && recordedHead != "" && head == recordedHead
	}
	return status, nil
}

// AssembleDeliveryUnit validates all member request worktrees, assembles the
// unit onto the current target branch in an isolated detached staging worktree
// (or directly reuses the single verified revision when base is unchanged),
// publishes refs/heads/<DeliveryBranch> atomically without touching
// TargetBranch, and invokes commit under verify-only ref locks. If commit fails,
// refs/heads/<DeliveryBranch> is rolled back cleanly.
func (m Manager) AssembleDeliveryUnit(
	ctx context.Context,
	in AssembleDeliveryUnitInput,
	commit func(AssembleDeliveryUnitResult) error,
) (AssembleDeliveryUnitResult, error) {
	repo, targetBaseRev, prevBranchRev, prevBranchExists, err := m.validateAssemblyInputs(ctx, in)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if err := m.validateDeliveryMembers(ctx, in.ProjectRoot, repo.commonDir, in.Members); err != nil {
		return AssembleDeliveryUnitResult{}, err
	}

	res, err := m.buildUnitRevision(ctx, in, repo, targetBaseRev)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if res.Outcome == domain.DeliveryUnitAssemblyOutcomeConflict {
		if commit != nil {
			if err := commit(res); err != nil {
				return AssembleDeliveryUnitResult{}, err
			}
		}
		if prevBranchExists {
			if err := deleteBranchRefIfMatch(ctx, in.ProjectRoot, in.DeliveryBranch, prevBranchRev); err != nil {
				return AssembleDeliveryUnitResult{}, gitFailure(err, fmt.Errorf("%w: cannot remove stale delivery branch %s after conflict", ErrBranchCollision, in.DeliveryBranch))
			}
			if in.ClearDeleteIntent != nil {
				if err := in.ClearDeleteIntent(prevBranchRev); err != nil {
					return AssembleDeliveryUnitResult{}, err
				}
			}
		}
		return res, nil
	}

	if in.SavePublishIntent != nil {
		if err := in.SavePublishIntent(prevBranchRev, res.AssembledRevision); err != nil {
			return AssembleDeliveryUnitResult{}, err
		}
	}
	if err := publishBranchRefAtomic(ctx, in.ProjectRoot, repo.objectFormat, in.DeliveryBranch, res.AssembledRevision, prevBranchRev, prevBranchExists); err != nil {
		m.maybeClearUnappliedPublishIntent(in, repo.objectFormat, prevBranchRev, prevBranchExists, res.AssembledRevision)
		return AssembleDeliveryUnitResult{}, err
	}
	verified := VerifiedDeliveryUnitGit{
		ProjectRoot:       in.ProjectRoot,
		RepoCommonDir:     repo.commonDir,
		ObjectFormat:      repo.objectFormat,
		TargetBranch:      in.TargetBranch,
		DeliveryBranch:    in.DeliveryBranch,
		BaseRevision:      res.BaseRevision,
		AssembledRevision: res.AssembledRevision,
	}
	var commitErr error
	if commit != nil {
		commitErr = verified.WithLockedRefs(ctx, func() error {
			return commit(res)
		})
	}
	if commitErr != nil {
		if rbErr := rollbackBranchRef(in.ProjectRoot, in.DeliveryBranch, res.AssembledRevision, prevBranchRev, prevBranchExists); rbErr == nil && in.ClearPublishIntent != nil {
			_ = in.ClearPublishIntent(prevBranchRev, res.AssembledRevision)
		}
		return AssembleDeliveryUnitResult{}, commitErr
	}
	return res, nil
}

func (m Manager) maybeClearUnappliedPublishIntent(in AssembleDeliveryUnitInput, objectFormat, prevRev string, prevExists bool, targetRev string) {
	if in.ClearPublishIntent == nil {
		return
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	actual, exists, err := lookupDirectBranchRef(checkCtx, defaultGitTimeout, in.ProjectRoot, in.DeliveryBranch, objectFormat)
	if err != nil {
		return
	}
	if (!prevExists && !exists) || (prevExists && exists && actual == prevRev) {
		_ = in.ClearPublishIntent(prevRev, targetRev)
	}
}

// VerifyDeliveryUnit performs read-only live Git verification that TargetBranch
// still points to expectedBase, DeliveryBranch points to expectedHead,
// expectedHead strictly descends from expectedBase, and every contributing
// member request workspace still matches its verified revision and cards.
func (m Manager) VerifyDeliveryUnit(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []DeliverySourceMember,
) (VerifiedDeliveryUnitGit, error) {
	return m.VerifyDeliveryUnitWithPrerequisites(ctx, projectRoot, targetBranch, deliveryBranch, expectedBase, expectedHead, members, nil)
}

// VerifyDeliveryUnitWithPrerequisites validates the target delivery unit AND
// every transitive prerequisite delivery unit in its dependency chain (requiring
// identical target base revision, intact direct delivery refs, ancestry, and
// verified member workspaces).
func (m Manager) VerifyDeliveryUnitWithPrerequisites(
	ctx context.Context,
	projectRoot, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []DeliverySourceMember,
	prereqs []DeliveryUnitPrerequisiteRef,
) (VerifiedDeliveryUnitGit, error) {
	return m.VerifyDeliveryUnitWithBinding(ctx, projectRoot, "", targetBranch, deliveryBranch, expectedBase, expectedHead, members, prereqs)
}

// VerifyDeliveryUnitWithBinding verifies the pinned repository common-dir and
// validates the target delivery unit AND every transitive prerequisite delivery
// unit in its dependency chain.
func (m Manager) VerifyDeliveryUnitWithBinding(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []DeliverySourceMember,
	prereqs []DeliveryUnitPrerequisiteRef,
) (VerifiedDeliveryUnitGit, error) {
	if err := validateDeliveryBranchPair(targetBranch, deliveryBranch); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if len(members) == 0 {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: at least one unit member required", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, members)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	for _, p := range prereqs {
		if _, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, p.Members); err != nil {
			return VerifiedDeliveryUnitGit{}, err
		}
	}
	if !validSHAForFormat(expectedBase, repo.objectFormat) || !validSHAForFormat(expectedHead, repo.objectFormat) {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: canonical base and assembled SHAs required", ErrInvalidInput)
	}
	if err := m.verifyTargetAndDeliveryBranch(ctx, projectRoot, repo, targetBranch, deliveryBranch, expectedBase, expectedHead, members); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if err := m.verifyPrerequisiteDeliveryRefs(ctx, projectRoot, repo, targetBranch, deliveryBranch, expectedBase, prereqs); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	return VerifiedDeliveryUnitGit{
		ProjectRoot:       projectRoot,
		RepoCommonDir:     repo.commonDir,
		ObjectFormat:      repo.objectFormat,
		TargetBranch:      targetBranch,
		DeliveryBranch:    deliveryBranch,
		BaseRevision:      expectedBase,
		AssembledRevision: expectedHead,
		Prerequisites:     append([]DeliveryUnitPrerequisiteRef{}, prereqs...),
	}, nil
}

func (m Manager) verifyTargetAndDeliveryBranch(
	ctx context.Context,
	projectRoot string,
	repo repoIdentity,
	targetBranch, deliveryBranch, expectedBase, expectedHead string,
	members []DeliverySourceMember,
) error {
	actualBase, baseExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return err
	}
	if !baseExists {
		return fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, targetBranch)
	}
	if actualBase != expectedBase {
		return fmt.Errorf("%w: target branch %s moved from %s to %s", ErrBaseRevisionChanged, targetBranch, expectedBase, actualBase)
	}
	actualHead, headExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, deliveryBranch, repo.objectFormat)
	if err != nil {
		return err
	}
	if !headExists || actualHead != expectedHead {
		return fmt.Errorf("%w: delivery branch %s tip %q != %s", ErrRevisionMismatch, deliveryBranch, actualHead, expectedHead)
	}
	if expectedHead == expectedBase {
		return fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	descends, err := isAncestor(ctx, defaultGitTimeout, projectRoot, expectedBase, expectedHead)
	if err != nil {
		return err
	}
	if !descends {
		return fmt.Errorf("%w: assembled revision %s does not descend from %s", ErrAncestryViolation, expectedHead, expectedBase)
	}
	return m.validateDeliveryMembers(ctx, projectRoot, repo.commonDir, members)
}

func (m Manager) verifyPrerequisiteDeliveryRefs(
	ctx context.Context,
	projectRoot string,
	repo repoIdentity,
	targetBranch, deliveryBranch, expectedBase string,
	prereqs []DeliveryUnitPrerequisiteRef,
) error {
	seen := map[string]bool{deliveryBranch: true}
	for _, p := range prereqs {
		if err := validateDeliveryBranchPair(targetBranch, p.DeliveryBranch); err != nil {
			return err
		}
		if seen[p.DeliveryBranch] {
			return fmt.Errorf("%w: duplicate prerequisite delivery branch %s", ErrBranchCollision, p.DeliveryBranch)
		}
		seen[p.DeliveryBranch] = true
		if p.BaseRevision != expectedBase {
			return fmt.Errorf("%w: prerequisite unit %s base %s != target base %s", ErrBaseRevisionChanged, p.UnitID, p.BaseRevision, expectedBase)
		}
		if !validSHAForFormat(p.AssembledRevision, repo.objectFormat) {
			return fmt.Errorf("%w: invalid prerequisite assembled SHA", ErrInvalidInput)
		}
		actualHead, headExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, p.DeliveryBranch, repo.objectFormat)
		if err != nil {
			return err
		}
		if !headExists || actualHead != p.AssembledRevision {
			return fmt.Errorf("%w: prerequisite delivery branch %s tip %q != %s", ErrRevisionMismatch, p.DeliveryBranch, actualHead, p.AssembledRevision)
		}
		if p.AssembledRevision == p.BaseRevision {
			return fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
		}
		descends, err := isAncestor(ctx, defaultGitTimeout, projectRoot, p.BaseRevision, p.AssembledRevision)
		if err != nil {
			return err
		}
		if !descends {
			return fmt.Errorf("%w: prerequisite revision %s does not descend from %s", ErrAncestryViolation, p.AssembledRevision, p.BaseRevision)
		}
		if err := m.validateDeliveryMembers(ctx, projectRoot, repo.commonDir, p.Members); err != nil {
			return err
		}
	}
	return nil
}

// CreateDeliveryUnitCheckout creates a clean ephemeral detached linked worktree
// at verified.AssembledRevision under the daemon's private worktrees root and
// returns its path alongside a cleanup function that removes it.
func (m Manager) CreateDeliveryUnitCheckout(ctx context.Context, verified VerifiedDeliveryUnitGit) (string, func(), error) {
	return m.createDetachedWorktree(ctx, verified.ProjectRoot, verified.RepoCommonDir, deliveryVerifyDirName, verified.AssembledRevision)
}

// WithDeliveryUnitCheckout creates a clean ephemeral detached linked worktree
// at verified.AssembledRevision under the daemon's private worktrees root,
// invokes fn with that checkout path, and unconditionally removes the checkout
// before returning.
func (m Manager) WithDeliveryUnitCheckout(ctx context.Context, verified VerifiedDeliveryUnitGit, fn func(workdir string) error) error {
	stagingPath, cleanup, err := m.CreateDeliveryUnitCheckout(ctx, verified)
	if err != nil {
		return err
	}
	defer cleanup()
	return fn(stagingPath)
}

// WithLockedRefs rechecks and locks both refs/heads/<TargetBranch> and
// refs/heads/<DeliveryBranch> under Git's own ref transaction while apply runs,
// then always aborts the transaction without changing any ref.
func (v VerifiedDeliveryUnitGit) WithLockedRefs(ctx context.Context, apply func() error) error {
	if !validAnyCommitSHA(v.BaseRevision) || !validAnyCommitSHA(v.AssembledRevision) {
		return ErrRevisionMismatch
	}
	if err := validateDeliveryBranchPair(v.TargetBranch, v.DeliveryBranch); err != nil {
		return err
	}
	lockCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	cmd := gitCommand(lockCtx, v.ProjectRoot, false, "-c", "core.hooksPath="+os.DevNull, "update-ref", "--stdin")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err = cmd.Start(); err != nil {
		return err
	}
	defer func() {
		timer := time.AfterFunc(time.Second, cancel)
		defer timer.Stop()
		_, _ = io.WriteString(in, "abort\n")
		_ = in.Close()
		_ = cmd.Wait()
	}()
	prepareCtx, done := context.WithTimeout(ctx, defaultGitTimeout)
	defer done()
	stop := context.AfterFunc(prepareCtx, cancel)
	defer stop()
	var txBuf strings.Builder
	txBuf.WriteString("start\noption no-deref\n")
	fmt.Fprintf(&txBuf, "verify refs/heads/%s %s\n", v.TargetBranch, v.BaseRevision)
	fmt.Fprintf(&txBuf, "verify refs/heads/%s %s\n", v.DeliveryBranch, v.AssembledRevision)
	for _, prereq := range v.Prerequisites {
		fmt.Fprintf(&txBuf, "verify refs/heads/%s %s\n", prereq.DeliveryBranch, prereq.AssembledRevision)
	}
	txBuf.WriteString("prepare\n")
	if _, err = io.WriteString(in, txBuf.String()); err != nil {
		return gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "start: ok" || !scanner.Scan() || scanner.Text() != "prepare: ok" || !stop() {
		// Distinguish base branch drift from delivery/prerequisite branch movement.
		if curBase, ok, baseErr := lookupDirectBranchRef(context.WithoutCancel(ctx), defaultGitTimeout, v.ProjectRoot, v.TargetBranch, v.ObjectFormat); baseErr == nil && ok && curBase != v.BaseRevision {
			return gitFailure(prepareCtx.Err(), ErrBaseRevisionChanged)
		}
		return gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	if err := v.ensureLockedRefsDirect(ctx); err != nil {
		return err
	}
	return apply()
}

func (v VerifiedDeliveryUnitGit) ensureLockedRefsDirect(ctx context.Context) error {
	if err := ensureDirectBranchRef(ctx, v.ProjectRoot, v.TargetBranch); err != nil {
		return err
	}
	if err := ensureDirectBranchRef(ctx, v.ProjectRoot, v.DeliveryBranch); err != nil {
		return err
	}
	for _, prereq := range v.Prerequisites {
		if err := ensureDirectBranchRef(ctx, v.ProjectRoot, prereq.DeliveryBranch); err != nil {
			return err
		}
	}
	return nil
}

func validateDeliveryBranchPair(targetBranch, deliveryBranch string) error {
	if !domain.ValidDeliveryBranchName(targetBranch) || !domain.ValidDeliveryBranchName(deliveryBranch) {
		return fmt.Errorf("%w: valid target and delivery branch names required", ErrInvalidInput)
	}
	if !isManagedDeliveryBranch(deliveryBranch) || deliveryBranch == targetBranch {
		return fmt.Errorf("%w: delivery branch must be isolated under %s or %s and distinct from target branch", ErrInvalidInput, DeliveryUnitBranchPrefix, domain.MergeTrainBranchPrefix)
	}
	return nil
}

func (m Manager) validateAssemblyInputs(ctx context.Context, in AssembleDeliveryUnitInput) (repoIdentity, string, string, bool, error) {
	if err := validateDeliveryBranchPair(in.TargetBranch, in.DeliveryBranch); err != nil {
		return repoIdentity{}, "", "", false, err
	}
	if len(in.Members) == 0 {
		return repoIdentity{}, "", "", false, fmt.Errorf("%w: at least one member request required", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, in.ProjectRoot, in.ExpectedRepoCommonDir, in.Members)
	if err != nil {
		return repoIdentity{}, "", "", false, err
	}
	targetBaseRev, targetExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, in.ProjectRoot, in.TargetBranch, repo.objectFormat)
	if err != nil {
		return repoIdentity{}, "", "", false, err
	}
	if !targetExists {
		return repoIdentity{}, "", "", false, fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, in.TargetBranch)
	}
	if err := checkDeliveryBranchAvailable(ctx, in.ProjectRoot, in.DeliveryBranch); err != nil {
		return repoIdentity{}, "", "", false, err
	}
	prevBranchRev, prevBranchExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, in.ProjectRoot, in.DeliveryBranch, repo.objectFormat)
	if err != nil {
		return repoIdentity{}, "", "", false, err
	}
	if err := verifyDeliveryBranchOwnership(in.DeliveryBranch, in.ExpectedPreviousRevision, prevBranchRev, prevBranchExists, repo.objectFormat); err != nil {
		return repoIdentity{}, "", "", false, err
	}
	return repo, targetBaseRev, prevBranchRev, prevBranchExists, nil
}

func verifyDeliveryBranchOwnership(branch, expectedPrev, actualPrev string, exists bool, objectFormat string) error {
	if expectedPrev == "" {
		if exists {
			return fmt.Errorf("%w: delivery branch %s already exists with unexpected commit %s", ErrBranchCollision, branch, actualPrev)
		}
		return nil
	}
	if !validSHAForFormat(expectedPrev, objectFormat) {
		return fmt.Errorf("%w: invalid expected previous delivery branch SHA", ErrInvalidInput)
	}
	if !exists {
		// Allow atomic recreation of a deleted local merge-train staging branch
		// (artel/mr/<id>) during fresh re-assembly while still rejecting any
		// existing ref whose tip disagrees with expectedPrev.
		if strings.HasPrefix(branch, domain.MergeTrainBranchPrefix) {
			return nil
		}
		return fmt.Errorf("%w: delivery branch %s tip %q does not match recorded owner revision %s", ErrBranchMismatch, branch, actualPrev, expectedPrev)
	}
	if actualPrev != expectedPrev {
		return fmt.Errorf("%w: delivery branch %s tip %q does not match recorded owner revision %s", ErrBranchMismatch, branch, actualPrev, expectedPrev)
	}
	return nil
}

func ensureDirectBranchRef(ctx context.Context, projectRoot, branch string) error {
	ref := "refs/heads/" + branch
	sym, code, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "symbolic-ref", "--no-recurse", "-q", ref)
	if err == nil && code == 0 && sym != "" {
		return fmt.Errorf("%w: branch %s must not be a symbolic ref", ErrBranchMismatch, branch)
	}
	if err != nil && code != 1 {
		return gitFailure(err, fmt.Errorf("%w: cannot verify direct branch ref %s", ErrBranchMismatch, branch))
	}
	return nil
}

func lookupDirectBranchRef(ctx context.Context, timeout time.Duration, repoDir, branch, objectFormat string) (string, bool, error) {
	if err := ensureDirectBranchRef(ctx, repoDir, branch); err != nil {
		return "", true, err
	}
	ref := "refs/heads/" + branch
	out, _, err := gitRunString(ctx, timeout, repoDir, true, "for-each-ref", "--format=%(refname)\t%(symref)\t%(objectname)", "--", ref)
	if err != nil {
		return "", false, err
	}
	if out == "" {
		return "", false, nil
	}
	for line := range strings.SplitSeq(out, "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != 3 || parts[0] != ref {
			continue
		}
		if parts[1] != "" {
			return "", true, fmt.Errorf("%w: branch %s must not be a symbolic ref", ErrBranchMismatch, branch)
		}
		sha := parts[2]
		if !validSHAForFormat(sha, objectFormat) {
			return "", true, fmt.Errorf("%w: invalid branch commit SHA for %s", ErrBranchMismatch, branch)
		}
		commitOK, err := isCommitObject(ctx, timeout, repoDir, sha, objectFormat)
		if err != nil {
			return "", true, err
		}
		if !commitOK {
			return "", true, fmt.Errorf("%w: branch %s does not point to a commit", ErrBranchMismatch, branch)
		}
		return sha, true, nil
	}
	return "", false, nil
}

func checkDeliveryBranchAvailable(ctx context.Context, projectRoot, deliveryBranch string) error {
	wantRef := "refs/heads/" + deliveryBranch
	entries, err := listWorktrees(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.branch == wantRef {
			return fmt.Errorf("%w: delivery branch %s is checked out in a worktree", ErrBranchCollision, deliveryBranch)
		}
	}
	root, _, _ := strings.Cut(deliveryBranch, "/")
	out, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "for-each-ref", "--format=%(refname)", "--", "refs/heads/"+root)
	if err != nil {
		return err
	}
	for name := range strings.SplitSeq(out, "\n") {
		if name == "" || name == wantRef {
			continue
		}
		if strings.HasPrefix(name, wantRef+"/") || strings.HasPrefix(wantRef, name+"/") {
			return fmt.Errorf("%w: delivery branch namespace %s collides with %s", ErrBranchCollision, deliveryBranch, name)
		}
	}
	return nil
}

func (m Manager) validateDeliveryMembers(ctx context.Context, projectRoot, repoCommonDir string, members []DeliverySourceMember) error {
	for _, member := range members {
		if member.Workspace.ProjectRoot != projectRoot || member.Workspace.RepoCommonDir != repoCommonDir {
			return fmt.Errorf("%w: member %s belongs to a different repository", ErrRepositoryMismatch, member.RequestID)
		}
		cardRevs := make([]string, len(member.Cards))
		for i, c := range member.Cards {
			cardRevs[i] = c.Revision
		}
		if _, err := m.ValidateCloseRevisions(ctx, member.Workspace, member.VerifiedRevision, cardRevs); err != nil {
			return err
		}
	}
	return nil
}

func (m Manager) buildUnitRevision(
	ctx context.Context,
	in AssembleDeliveryUnitInput,
	repo repoIdentity,
	targetBaseRev string,
) (AssembleDeliveryUnitResult, error) {
	if in.ResolvedRevision != "" {
		return validateResolvedUnitRevision(ctx, in, repo, targetBaseRev)
	}
	// Unchanged base with a single verified member reuses the exact verified
	// commit without creating a synthetic commit or staging worktree.
	if len(in.Members) == 1 && targetBaseRev == in.Members[0].Workspace.BaseRevision {
		return AssembleDeliveryUnitResult{
			Outcome:           domain.DeliveryUnitAssemblyOutcomeAssembled,
			BaseRevision:      targetBaseRev,
			AssembledRevision: in.Members[0].VerifiedRevision,
			DeliveryBranch:    in.DeliveryBranch,
			HadConflict:       false,
		}, nil
	}
	return m.assembleInStagingWorktree(ctx, in, repo, targetBaseRev)
}

func validateResolvedUnitRevision(
	ctx context.Context,
	in AssembleDeliveryUnitInput,
	repo repoIdentity,
	targetBaseRev string,
) (AssembleDeliveryUnitResult, error) {
	if !validSHAForFormat(in.ExpectedConflictBase, repo.objectFormat) {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: recorded conflict base_revision required for resolved_revision", ErrInvalidInput)
	}
	if targetBaseRev != in.ExpectedConflictBase {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: target branch %s moved from conflict base %s to %s", ErrBaseRevisionChanged, in.TargetBranch, in.ExpectedConflictBase, targetBaseRev)
	}
	if !validSHAForFormat(in.ResolvedRevision, repo.objectFormat) {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: canonical resolved_revision SHA required", ErrInvalidInput)
	}
	ok, err := isCommitObject(ctx, defaultGitTimeout, in.ProjectRoot, in.ResolvedRevision, repo.objectFormat)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if !ok {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: resolved_revision %s is not a commit in repository", ErrAncestryViolation, in.ResolvedRevision)
	}
	if in.ResolvedRevision == targetBaseRev {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	descends, err := isAncestor(ctx, defaultGitTimeout, in.ProjectRoot, targetBaseRev, in.ResolvedRevision)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if !descends {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: resolved_revision %s does not descend from target base %s", ErrAncestryViolation, in.ResolvedRevision, targetBaseRev)
	}
	for _, member := range in.Members {
		if in.ResolvedRevision == member.VerifiedRevision {
			return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: resolved_revision must be a resolved commit distinct from unmerged member %s", ErrAncestryViolation, member.RequestID)
		}
		includesMember, err := isAncestor(ctx, defaultGitTimeout, in.ProjectRoot, member.VerifiedRevision, in.ResolvedRevision)
		if err != nil {
			return AssembleDeliveryUnitResult{}, err
		}
		if !includesMember {
			return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: resolved_revision %s does not descend from member %s revision %s", ErrAncestryViolation, in.ResolvedRevision, member.RequestID, member.VerifiedRevision)
		}
	}
	return AssembleDeliveryUnitResult{
		Outcome:           domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision:      targetBaseRev,
		AssembledRevision: in.ResolvedRevision,
		DeliveryBranch:    in.DeliveryBranch,
		HadConflict:       true,
	}, nil
}

func (m Manager) assembleInStagingWorktree(
	ctx context.Context,
	in AssembleDeliveryUnitInput,
	repo repoIdentity,
	targetBaseRev string,
) (AssembleDeliveryUnitResult, error) {
	stagingPath, cleanup, err := m.createDetachedWorktree(ctx, in.ProjectRoot, repo.commonDir, deliveryStagingDirName, targetBaseRev)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	defer cleanup()

	for _, member := range in.Members {
		conflictSummary, err := applyMemberInStaging(ctx, in.ProjectRoot, stagingPath, in.TargetBranch, targetBaseRev, member)
		if err != nil {
			return AssembleDeliveryUnitResult{}, err
		}
		if conflictSummary != "" {
			return AssembleDeliveryUnitResult{
				Outcome:         domain.DeliveryUnitAssemblyOutcomeConflict,
				BaseRevision:    targetBaseRev,
				DeliveryBranch:  in.DeliveryBranch,
				HadConflict:     true,
				ConflictSummary: conflictSummary,
			}, nil
		}
	}

	assembledRev, _, err := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	if err != nil || !validSHAForFormat(assembledRev, repo.objectFormat) {
		return AssembleDeliveryUnitResult{}, gitFailure(err, fmt.Errorf("%w: assembled staging HEAD unavailable", ErrInvalidRepository))
	}
	if assembledRev == targetBaseRev {
		return AssembleDeliveryUnitResult{
			Outcome:         domain.DeliveryUnitAssemblyOutcomeConflict,
			BaseRevision:    targetBaseRev,
			DeliveryBranch:  in.DeliveryBranch,
			HadConflict:     true,
			ConflictSummary: "assembled delivery contains no remaining diff beyond target branch " + in.TargetBranch,
		}, nil
	}
	descends, err := isAncestor(ctx, defaultGitTimeout, in.ProjectRoot, targetBaseRev, assembledRev)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if !descends {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: assembled commit does not descend from target base", ErrAncestryViolation)
	}
	return AssembleDeliveryUnitResult{
		Outcome:           domain.DeliveryUnitAssemblyOutcomeAssembled,
		BaseRevision:      targetBaseRev,
		AssembledRevision: assembledRev,
		DeliveryBranch:    in.DeliveryBranch,
		HadConflict:       false,
	}, nil
}

func (m Manager) createDetachedWorktree(ctx context.Context, projectRoot, repoCommonDir, subDir, commitSHA string) (string, func(), error) {
	worktreesRoot, err := worktreesRootPath(m.DataDir)
	if err != nil {
		return "", nil, err
	}
	if err := local.EnsurePrivateDir(worktreesRoot); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	parentDir := filepath.Join(worktreesRoot, subDir)
	if err := local.CheckNoSymlinks(parentDir); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	if err := local.EnsurePrivateDir(parentDir); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrUnsafePath, err)
	}
	stagingPath := filepath.Join(parentDir, uuid.NewV4().String())
	if err := rejectPathOverlaps(worktreesRoot, stagingPath, m.DataDir, projectRoot, repoCommonDir, m.ForbiddenRoots); err != nil {
		return "", nil, err
	}
	if _, _, err := gitRunDelivery(ctx, time.Minute, projectRoot, "",
		"worktree", "add", "--detach", "--", stagingPath, commitSHA); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrInvalidRepository, err)
	}
	wtGitDir := resolveOwnedWorktreeAdminDir(ctx, stagingPath, repoCommonDir)
	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// Remove ONLY this ephemeral detached checkout and its own admin entry;
		// never invoke global `git worktree prune`.
		_, _, _ = gitRunDelivery(cleanCtx, 10*time.Second, projectRoot, "", "worktree", "remove", "--force", "--", stagingPath)
		_ = os.RemoveAll(stagingPath)
		if wtGitDir != "" {
			_ = os.RemoveAll(wtGitDir)
		}
	}
	return stagingPath, cleanup, nil
}

func resolveOwnedWorktreeAdminDir(ctx context.Context, stagingPath, repoCommonDir string) string {
	wtGitDir, _, err := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil || wtGitDir == "" || local.CheckNoSymlinks(wtGitDir) != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(wtGitDir)
	if err != nil || resolved != wtGitDir {
		return ""
	}
	worktreesAdmin := filepath.Join(repoCommonDir, "worktrees")
	if wtGitDir == worktreesAdmin || !within(worktreesAdmin, wtGitDir) {
		return ""
	}
	return wtGitDir
}

func applyMemberInStaging(
	ctx context.Context,
	projectRoot, stagingPath, targetBranch, targetBaseRev string,
	member DeliverySourceMember,
) (string, error) {
	revRange := member.Workspace.BaseRevision + ".." + member.VerifiedRevision
	mergesOut, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "rev-list", "--merges", "--max-count=1", revRange)
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: cannot inspect member commit range", ErrInvalidRepository))
	}
	if strings.TrimSpace(mergesOut) != "" {
		return mergeMemberInStaging(ctx, projectRoot, stagingPath, targetBranch, targetBaseRev, member)
	}
	metadata, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "show", "-s", "--format=%cI%n%P", member.VerifiedRevision)
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: cannot inspect commit metadata", ErrInvalidRepository))
	}
	committerDate, parent, ok := strings.Cut(metadata, "\n")
	if !ok || !validAnyCommitSHA(parent) {
		return "", fmt.Errorf("%w: expected a single parent for a linear request", ErrInvalidRepository)
	}
	pick := member.VerifiedRevision
	if parent != member.Workspace.BaseRevision {
		// Replay only the accepted tree delta. A temporary addition followed by
		// a deletion could otherwise erase another member's identical addition.
		// commit-tree writes an object without moving the request branch or HEAD.
		out, _, err := gitRunDeliveryAuthored(ctx, defaultGitTimeout, stagingPath, committerDate,
			"commit-tree", member.VerifiedRevision+"^{tree}", "-p", member.Workspace.BaseRevision,
			"-m", "Assemble delivery request "+member.RequestID+" at "+member.VerifiedRevision)
		pick = strings.TrimSpace(string(out))
		if err != nil || !validAnyCommitSHA(pick) {
			return "", gitFailure(err, fmt.Errorf("%w: cannot prepare verified request delta", ErrInvalidRepository))
		}
	}
	_, _, cpErr := gitRunDelivery(ctx, time.Minute, stagingPath, committerDate, "cherry-pick", "--no-edit", pick)
	if cpErr == nil {
		return "", nil
	}
	return handleCherryPickFailure(ctx, stagingPath, targetBranch, member.RequestID, cpErr)
}

func handleCherryPickFailure(ctx context.Context, stagingPath, targetBranch, requestID string, cpErr error) (string, error) {
	unmerged, _, _ := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "diff", "--name-only", "--diff-filter=U")
	_, cpHeadCode, cpHeadErr := gitRun(ctx, defaultGitTimeout, stagingPath, true, "rev-parse", "--verify", "-q", "CHERRY_PICK_HEAD")
	hasCPHead := cpHeadErr == nil && cpHeadCode == 0

	if strings.TrimSpace(unmerged) != "" {
		_, _, _ = gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "cherry-pick", "--abort")
		return formatConflictSummary(requestID, targetBranch, unmerged), nil
	}
	if hasCPHead {
		// Empty cherry-pick occurs when target_branch already contains the exact commit diff.
		statusOut, _, statusErr := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "status", "--porcelain")
		if statusErr == nil && strings.TrimSpace(statusOut) == "" {
			if _, _, skipErr := gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "cherry-pick", "--skip"); skipErr == nil {
				return "", nil
			}
		}
		_, _, _ = gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "cherry-pick", "--abort")
		return formatConflictSummary(requestID, targetBranch, ""), nil
	}
	return "", gitFailure(cpErr, fmt.Errorf("%w: %w", ErrInvalidRepository, cpErr))
}

func mergeMemberInStaging(
	ctx context.Context,
	projectRoot, stagingPath, targetBranch, targetBaseRev string,
	member DeliverySourceMember,
) (string, error) {
	descends, err := isAncestor(ctx, defaultGitTimeout, projectRoot, member.Workspace.BaseRevision, targetBaseRev)
	if err != nil {
		return "", err
	}
	if !descends {
		return "conflict applying request " + member.RequestID + " onto " + targetBranch + ": merge commits cannot be replayed across diverged target base", nil
	}
	committerDate, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "show", "-s", "--format=%cI", member.VerifiedRevision)
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: cannot inspect commit metadata", ErrInvalidRepository))
	}
	_, _, mergeErr := gitRunDeliveryAuthored(ctx, time.Minute, stagingPath, committerDate,
		"merge", "--no-ff", "--no-edit", "-m", "Assemble delivery request "+member.RequestID, member.VerifiedRevision)
	if mergeErr == nil {
		return "", nil
	}
	unmerged, _, _ := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "diff", "--name-only", "--diff-filter=U")
	_, mergeHeadCode, mergeHeadErr := gitRun(ctx, defaultGitTimeout, stagingPath, true, "rev-parse", "--verify", "-q", "MERGE_HEAD")
	if strings.TrimSpace(unmerged) != "" || (mergeHeadErr == nil && mergeHeadCode == 0) {
		_, _, _ = gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "merge", "--abort")
		return formatConflictSummary(member.RequestID, targetBranch, unmerged), nil
	}
	return "", gitFailure(mergeErr, fmt.Errorf("%w: %w", ErrInvalidRepository, mergeErr))
}

func formatConflictSummary(requestID, targetBranch, unmergedRaw string) string {
	var files []string
	for line := range strings.SplitSeq(unmergedRaw, "\n") {
		f := strings.TrimSpace(line)
		if f != "" {
			files = append(files, f)
		}
	}
	msg := "conflict applying request " + requestID + " onto " + targetBranch
	if len(files) > 0 {
		msg += ": " + strings.Join(files, ", ")
	}
	return truncateValidUTF8Bytes(msg, 900)
}

func truncateValidUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(min(len(s), maxBytes))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			i++
			continue
		}
		if b.Len()+size > maxBytes {
			break
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

func zeroSHAForFormat(objectFormat string) string {
	if objectFormat == "sha256" {
		return strings.Repeat("0", 64)
	}
	return strings.Repeat("0", 40)
}

func publishBranchRefAtomic(ctx context.Context, projectRoot, objectFormat, branch, newRev, prevRev string, prevExists bool) error {
	if !isManagedDeliveryBranch(branch) {
		return fmt.Errorf("%w: refusing to update non-delivery branch %s", ErrInvalidInput, branch)
	}
	if err := ensureDirectBranchRef(ctx, projectRoot, branch); err != nil {
		return err
	}
	if err := checkDeliveryBranchAvailable(ctx, projectRoot, branch); err != nil {
		return err
	}
	oldRev := zeroSHAForFormat(objectFormat)
	if prevExists {
		oldRev = prevRev
	}
	_, _, err := gitRunDelivery(ctx, defaultGitTimeout, projectRoot, "",
		"update-ref", "--no-deref", "refs/heads/"+branch, newRev, oldRev)
	if err != nil {
		return gitFailure(err, fmt.Errorf("%w: cannot update delivery branch %s", ErrBranchCollision, branch))
	}
	return nil
}

func deleteBranchRefIfMatch(ctx context.Context, projectRoot, branch, expectRev string) error {
	if !isManagedDeliveryBranch(branch) {
		return fmt.Errorf("%w: refusing to delete non-delivery branch %s", ErrInvalidInput, branch)
	}
	if err := ensureDirectBranchRef(ctx, projectRoot, branch); err != nil {
		return err
	}
	if err := checkDeliveryBranchAvailable(ctx, projectRoot, branch); err != nil {
		return err
	}
	_, _, err := gitRunDelivery(ctx, defaultGitTimeout, projectRoot, "",
		"update-ref", "--no-deref", "-d", "refs/heads/"+branch, expectRev)
	return err
}

func rollbackBranchRef(projectRoot, branch, createdRev, prevRev string, prevExists bool) error {
	rbCtx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	return rollbackBranchRefErr(rbCtx, projectRoot, branch, createdRev, prevRev, prevExists)
}

func rollbackBranchRefErr(ctx context.Context, projectRoot, branch, createdRev, prevRev string, prevExists bool) error {
	if !isManagedDeliveryBranch(branch) {
		return fmt.Errorf("%w: refusing to rollback non-delivery branch %s", ErrInvalidInput, branch)
	}
	if err := ensureDirectBranchRef(ctx, projectRoot, branch); err != nil {
		return err
	}
	if err := checkDeliveryBranchAvailable(ctx, projectRoot, branch); err != nil {
		return err
	}
	if !prevExists {
		if err := deleteBranchRefIfMatch(ctx, projectRoot, branch, createdRev); err != nil {
			return gitFailure(err, fmt.Errorf("%w: cannot rollback delivery branch %s", ErrBranchCollision, branch))
		}
		return nil
	}
	if _, _, err := gitRunDelivery(ctx, defaultGitTimeout, projectRoot, "",
		"update-ref", "--no-deref", "refs/heads/"+branch, prevRev, createdRev); err != nil {
		return gitFailure(err, fmt.Errorf("%w: cannot rollback delivery branch %s", ErrBranchCollision, branch))
	}
	return nil
}

func deliveryGitEnv(committerDate string, setAuthor bool) []string {
	base := isolatedGitEnv(false)
	env := make([]string, 0, len(base)+11)
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL",
			"GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE",
			"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_AUTHOR_DATE":
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_COMMITTER_NAME=Artel Delivery",
		"GIT_COMMITTER_EMAIL=artel-delivery@local.invalid",
	)
	if committerDate != "" {
		env = append(env, "GIT_COMMITTER_DATE="+committerDate)
	}
	if setAuthor {
		env = append(env,
			"GIT_AUTHOR_NAME=Artel Delivery",
			"GIT_AUTHOR_EMAIL=artel-delivery@local.invalid",
		)
		if committerDate != "" {
			env = append(env, "GIT_AUTHOR_DATE="+committerDate)
		}
	}
	return env
}

func gitRunDelivery(ctx context.Context, timeout time.Duration, dir, committerDate string, args ...string) ([]byte, int, error) {
	return gitRunDeliveryEnv(ctx, timeout, dir, committerDate, false, args...)
}

func gitRunDeliveryAuthored(ctx context.Context, timeout time.Duration, dir, committerDate string, args ...string) ([]byte, int, error) {
	return gitRunDeliveryEnv(ctx, timeout, dir, committerDate, true, args...)
}

func gitRunDeliveryEnv(ctx context.Context, timeout time.Duration, dir, committerDate string, setAuthor bool, args ...string) ([]byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false"}, args...)
	cmd := gitCommand(runCtx, dir, false, fullArgs...)
	cmd.Env = deliveryGitEnv(committerDate, setAuthor)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if cmd.Process != nil {
		_ = cmd.Cancel()
	}
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return out.Bytes(), 0, nil
	}
	if runCtx.Err() != nil {
		return nil, -1, runCtx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return out.Bytes(), exitErr.ExitCode(), fmt.Errorf("git %s failed: %w", args[0], exitErr)
	}
	return out.Bytes(), -1, fmt.Errorf("git %s failed: %w", args[0], err)
}
