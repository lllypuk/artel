package worktree

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

const defaultChainDiffMaxFiles = 200

// VerifyFollowUpParentRevision verifies read-only that resultRev is a real
// commit object in the parent's canonical Git repository and descends from
// baseRev, without requiring the parent's linked worktree directory to still
// exist on disk (so follow-ups keep working after worktree cleanup).
func (m Manager) VerifyFollowUpParentRevision(
	ctx context.Context,
	projectRoot, expectedRepoCommonDir, baseRev, resultRev string,
) (string, error) {
	if err := validateProjectRootPath(projectRoot); err != nil {
		return "", err
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		return "", err
	}
	if expectedRepoCommonDir != "" && repo.commonDir != expectedRepoCommonDir {
		return "", fmt.Errorf("%w: expected %s, got %s", ErrRepositoryMismatch, expectedRepoCommonDir, repo.commonDir)
	}
	okResult, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, resultRev, repo.objectFormat)
	if err != nil {
		return "", err
	}
	if !okResult {
		return "", fmt.Errorf("%w: parent result revision %s unavailable in repository", ErrInvalidRepository, resultRev)
	}
	if baseRev != "" {
		okBase, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, baseRev, repo.objectFormat)
		if err != nil {
			return "", err
		}
		if !okBase {
			return "", fmt.Errorf("%w: parent base revision %s unavailable in repository", ErrInvalidRepository, baseRev)
		}
		anc, err := isAncestor(ctx, defaultGitTimeout, projectRoot, baseRev, resultRev)
		if err != nil {
			return "", err
		}
		if !anc {
			return "", fmt.Errorf("%w: parent result revision %s does not descend from %s", ErrAncestryViolation, resultRev, baseRev)
		}
	}
	return repo.commonDir, nil
}

// InspectRevisionRangeDiff computes a bounded, read-only diff summary between
// two verified commits in projectRoot without requiring any intermediate
// request worktree to remain on disk.
func (m Manager) InspectRevisionRangeDiff(
	ctx context.Context,
	projectRoot, expectedRepoCommonDir, baseRev, headRev string,
	maxFiles int,
) domain.ChainDiffSummary {
	if maxFiles <= 0 {
		maxFiles = defaultChainDiffMaxFiles
	}
	out := domain.ChainDiffSummary{
		BaseRevision: baseRev,
		HeadRevision: headRev,
		Range:        baseRev + ".." + headRev,
		Files:        []string{},
	}
	if !validAnyCommitSHA(baseRev) || !validAnyCommitSHA(headRev) {
		out.UnavailableReason = "invalid_revision"
		return out
	}
	if err := validateProjectRootPath(projectRoot); err != nil {
		out.UnavailableReason = "invalid_repository"
		return out
	}
	repo, err := inspectRepoIdentity(ctx, defaultGitTimeout, projectRoot)
	if err != nil {
		out.UnavailableReason = "invalid_repository"
		return out
	}
	if expectedRepoCommonDir != "" && repo.commonDir != expectedRepoCommonDir {
		out.UnavailableReason = "repository_mismatch"
		return out
	}
	okBase, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, baseRev, repo.objectFormat)
	if err != nil || !okBase {
		out.UnavailableReason = "base_revision_unavailable"
		return out
	}
	okHead, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, headRev, repo.objectFormat)
	if err != nil || !okHead {
		out.UnavailableReason = "head_revision_unavailable"
		return out
	}
	countStr, _, err := gitRunString(ctx, defaultGitTimeout, projectRoot, true, "rev-list", "--count", baseRev+".."+headRev)
	if err != nil {
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	commitCount, err := strconv.Atoi(strings.TrimSpace(countStr))
	if err != nil || commitCount < 0 {
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	rawFiles, _, err := gitRun(ctx, defaultGitTimeout, projectRoot, true, "diff", "--name-only", "-z", baseRev+".."+headRev)
	if err != nil {
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	parts := bytes.Split(rawFiles, []byte{0})
	files := make([]string, 0, min(len(parts), maxFiles))
	truncated := false
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		if len(files) >= maxFiles {
			truncated = true
			break
		}
		files = append(files, string(p))
	}
	out.Available = true
	out.CommitCount = commitCount
	out.Files = files
	out.Truncated = truncated
	return out
}
