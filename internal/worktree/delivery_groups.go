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
	TargetBranch             string
	DeliveryBranch           string
	ExpectedPreviousRevision string
	ExpectedConflictBase     string
	Members                  []DeliverySourceMember
	ResolvedRevision         string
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

// LookupTargetBranchHead reads the current commit SHA of refs/heads/<branch>
// without mutating repository state.
func (m Manager) LookupTargetBranchHead(ctx context.Context, projectRoot, targetBranch string) (string, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return "", fmt.Errorf("%w: invalid target branch name", ErrInvalidInput)
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		return "", err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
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

// ListRevisionChangedFiles returns the sorted unique list of repository-relative
// file paths changed in baseRev..headRev without mutating repository state.
func (m Manager) ListRevisionChangedFiles(ctx context.Context, projectRoot, baseRev, headRev string) ([]string, error) {
	if err := validateProjectRootPath(projectRoot); err != nil {
		return nil, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return nil, err
	}
	if !validSHAForFormat(baseRev, repo.objectFormat) || !validSHAForFormat(headRev, repo.objectFormat) {
		return nil, fmt.Errorf("%w: invalid revision for diff", ErrInvalidInput)
	}
	out, _, err := gitRunDelivery(ctx, defaultGitTimeout, projectRoot, "", "diff", "--name-only", "-z", baseRev+".."+headRev)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot inspect changed files", ErrInvalidRepository)
	}
	files := []string{}
	seen := map[string]bool{}
	for _, raw := range bytes.Split(out, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		path := string(raw)
		if !seen[path] {
			seen[path] = true
			files = append(files, path)
		}
	}
	slices.Sort(files)
	return files, nil
}

// InspectDeliveryUnitGit performs read-only inspection of live target and
// delivery branch refs to detect base drift or branch tampering.
func (m Manager) InspectDeliveryUnitGit(ctx context.Context, projectRoot, targetBranch, deliveryBranch, recordedBase, recordedHead string) (DeliveryUnitGitStatus, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return DeliveryUnitGitStatus{}, fmt.Errorf("%w: invalid target branch name", ErrInvalidInput)
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		return DeliveryUnitGitStatus{}, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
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
			_ = deleteBranchRefIfMatch(ctx, in.ProjectRoot, in.DeliveryBranch, prevBranchRev)
		}
		return res, nil
	}

	if err := publishBranchRefAtomic(ctx, in.ProjectRoot, repo.objectFormat, in.DeliveryBranch, res.AssembledRevision, prevBranchRev, prevBranchExists); err != nil {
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
		rollbackBranchRef(in.ProjectRoot, in.DeliveryBranch, res.AssembledRevision, prevBranchRev, prevBranchExists)
		return AssembleDeliveryUnitResult{}, commitErr
	}
	return res, nil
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
	if err := validateDeliveryBranchPair(targetBranch, deliveryBranch); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if len(members) == 0 {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: at least one unit member required", ErrInvalidInput)
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if !validSHAForFormat(expectedBase, repo.objectFormat) || !validSHAForFormat(expectedHead, repo.objectFormat) {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: canonical base and assembled SHAs required", ErrInvalidInput)
	}
	actualBase, baseExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if !baseExists {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, targetBranch)
	}
	if actualBase != expectedBase {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: target branch %s moved from %s to %s", ErrBaseRevisionChanged, targetBranch, expectedBase, actualBase)
	}
	actualHead, headExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, deliveryBranch, repo.objectFormat)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if !headExists || actualHead != expectedHead {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: delivery branch %s tip %q != %s", ErrRevisionMismatch, deliveryBranch, actualHead, expectedHead)
	}
	if expectedHead == expectedBase {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	descends, err := isAncestor(ctx, defaultGitTimeout, projectRoot, expectedBase, expectedHead)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if !descends {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: assembled revision %s does not descend from %s", ErrAncestryViolation, expectedHead, expectedBase)
	}
	if err := m.validateDeliveryMembers(ctx, projectRoot, repo.commonDir, members); err != nil {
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
	}, nil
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
	txScript := fmt.Sprintf("start\noption no-deref\nverify refs/heads/%s %s\nverify refs/heads/%s %s\nprepare\n",
		v.TargetBranch, v.BaseRevision, v.DeliveryBranch, v.AssembledRevision)
	if _, err = io.WriteString(in, txScript); err != nil {
		return gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	scanner := bufio.NewScanner(out)
	if !scanner.Scan() || scanner.Text() != "start: ok" || !scanner.Scan() || scanner.Text() != "prepare: ok" || !stop() {
		// Distinguish base branch drift from delivery branch movement for clearer diagnostics.
		if curBase, ok, baseErr := lookupDirectBranchRef(context.WithoutCancel(ctx), defaultGitTimeout, v.ProjectRoot, v.TargetBranch, v.ObjectFormat); baseErr == nil && ok && curBase != v.BaseRevision {
			return gitFailure(prepareCtx.Err(), ErrBaseRevisionChanged)
		}
		return gitFailure(prepareCtx.Err(), ErrRevisionMismatch)
	}
	if err := ensureDirectBranchRef(ctx, v.ProjectRoot, v.TargetBranch); err != nil {
		return err
	}
	if err := ensureDirectBranchRef(ctx, v.ProjectRoot, v.DeliveryBranch); err != nil {
		return err
	}
	return apply()
}

func validateDeliveryBranchPair(targetBranch, deliveryBranch string) error {
	if !domain.ValidDeliveryBranchName(targetBranch) || !domain.ValidDeliveryBranchName(deliveryBranch) {
		return fmt.Errorf("%w: valid target and delivery branch names required", ErrInvalidInput)
	}
	if !strings.HasPrefix(deliveryBranch, DeliveryUnitBranchPrefix) || deliveryBranch == targetBranch {
		return fmt.Errorf("%w: delivery branch must be isolated under %s and distinct from target branch", ErrInvalidInput, DeliveryUnitBranchPrefix)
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
	if err := validateProjectRootPath(in.ProjectRoot); err != nil {
		return repoIdentity{}, "", "", false, err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, in.ProjectRoot)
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
	if !exists || actualPrev != expectedPrev {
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
	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _, _ = gitRunDelivery(cleanCtx, 10*time.Second, projectRoot, "", "worktree", "remove", "--force", "--", stagingPath)
		_ = os.RemoveAll(stagingPath)
		_, _, _ = gitRunDelivery(cleanCtx, 10*time.Second, projectRoot, "", "worktree", "prune")
	}
	return stagingPath, cleanup, nil
}

func applyMemberInStaging(
	ctx context.Context,
	projectRoot, stagingPath, targetBranch, targetBaseRev string,
	member DeliverySourceMember,
) (string, error) {
	revRange := member.Workspace.BaseRevision + ".." + member.VerifiedRevision
	mergesOut, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "rev-list", "--merges", revRange)
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: cannot inspect member commit range", ErrInvalidRepository))
	}
	if strings.TrimSpace(mergesOut) != "" {
		return mergeMemberInStaging(ctx, projectRoot, stagingPath, targetBranch, targetBaseRev, member)
	}
	commitsOut, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "rev-list", "--reverse", revRange)
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: cannot list member commits", ErrInvalidRepository))
	}
	commits := strings.Fields(commitsOut)
	if len(commits) == 0 {
		return "", fmt.Errorf("%w: %w", ErrAncestryViolation, ErrNoSubmittedWork)
	}
	for _, commitSHA := range commits {
		committerDate, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "show", "-s", "--format=%cI", commitSHA)
		if err != nil {
			return "", gitFailure(err, fmt.Errorf("%w: cannot inspect commit metadata", ErrInvalidRepository))
		}
		_, _, cpErr := gitRunDelivery(ctx, time.Minute, stagingPath, committerDate, "cherry-pick", "--no-edit", commitSHA)
		if cpErr == nil {
			continue
		}
		summary, handled, handleErr := handleCherryPickFailure(ctx, stagingPath, targetBranch, member.RequestID, cpErr)
		if handleErr != nil {
			return "", handleErr
		}
		if handled {
			return summary, nil
		}
	}
	return "", nil
}

func handleCherryPickFailure(ctx context.Context, stagingPath, targetBranch, requestID string, cpErr error) (string, bool, error) {
	unmerged, _, _ := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "diff", "--name-only", "--diff-filter=U")
	_, cpHeadCode, cpHeadErr := gitRun(ctx, defaultGitTimeout, stagingPath, true, "rev-parse", "--verify", "-q", "CHERRY_PICK_HEAD")
	hasCPHead := cpHeadErr == nil && cpHeadCode == 0

	if strings.TrimSpace(unmerged) != "" {
		_, _, _ = gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "cherry-pick", "--abort")
		return formatConflictSummary(requestID, targetBranch, unmerged), true, nil
	}
	if hasCPHead {
		// Empty cherry-pick occurs when target_branch already contains the exact commit diff.
		statusOut, _, statusErr := gitRunString(ctx, defaultGitTimeout, stagingPath, true, "status", "--porcelain")
		if statusErr == nil && strings.TrimSpace(statusOut) == "" {
			if _, _, skipErr := gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "cherry-pick", "--skip"); skipErr == nil {
				return "", false, nil
			}
		}
		_, _, _ = gitRunDelivery(ctx, defaultGitTimeout, stagingPath, "", "cherry-pick", "--abort")
		return formatConflictSummary(requestID, targetBranch, ""), true, nil
	}
	return "", false, gitFailure(cpErr, fmt.Errorf("%w: %w", ErrInvalidRepository, cpErr))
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
	_, _, mergeErr := gitRunDelivery(ctx, time.Minute, stagingPath, committerDate,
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
	if len(msg) > 900 {
		msg = msg[:900]
	}
	return msg
}

func zeroSHAForFormat(objectFormat string) string {
	if objectFormat == "sha256" {
		return strings.Repeat("0", 64)
	}
	return strings.Repeat("0", 40)
}

func publishBranchRefAtomic(ctx context.Context, projectRoot, objectFormat, branch, newRev, prevRev string, prevExists bool) error {
	if !strings.HasPrefix(branch, DeliveryUnitBranchPrefix) {
		return fmt.Errorf("%w: refusing to update non-delivery branch %s", ErrInvalidInput, branch)
	}
	if err := ensureDirectBranchRef(ctx, projectRoot, branch); err != nil {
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
	if !strings.HasPrefix(branch, DeliveryUnitBranchPrefix) {
		return fmt.Errorf("%w: refusing to delete non-delivery branch %s", ErrInvalidInput, branch)
	}
	if err := ensureDirectBranchRef(ctx, projectRoot, branch); err != nil {
		return err
	}
	_, _, err := gitRunDelivery(ctx, defaultGitTimeout, projectRoot, "",
		"update-ref", "--no-deref", "-d", "refs/heads/"+branch, expectRev)
	return err
}

func rollbackBranchRef(projectRoot, branch, createdRev, prevRev string, prevExists bool) {
	if !strings.HasPrefix(branch, DeliveryUnitBranchPrefix) {
		return
	}
	rbCtx, cancel := context.WithTimeout(context.Background(), defaultGitTimeout)
	defer cancel()
	if err := ensureDirectBranchRef(rbCtx, projectRoot, branch); err != nil {
		return
	}
	if !prevExists {
		_ = deleteBranchRefIfMatch(rbCtx, projectRoot, branch, createdRev)
		return
	}
	_, _, _ = gitRunDelivery(rbCtx, defaultGitTimeout, projectRoot, "",
		"update-ref", "--no-deref", "refs/heads/"+branch, prevRev, createdRev)
}

func deliveryGitEnv(committerDate string) []string {
	base := isolatedGitEnv(false)
	env := make([]string, 0, len(base)+8)
	for _, entry := range base {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL", "GIT_COMMITTER_DATE":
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
	return env
}

func gitRunDelivery(ctx context.Context, timeout time.Duration, dir, committerDate string, args ...string) ([]byte, int, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := append([]string{"-c", "core.hooksPath=" + os.DevNull, "-c", "commit.gpgsign=false"}, args...)
	cmd := gitCommand(runCtx, dir, false, fullArgs...)
	cmd.Env = deliveryGitEnv(committerDate)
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
