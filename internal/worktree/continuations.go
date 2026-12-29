package worktree

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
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

const defaultDiffPatchMaxBytes = 512 * 1024

// InspectRevisionRangePatch produces a bounded, read-only, escape-safe unified
// patch for baseRev..headRev from the verified repository common dir (working
// even after linked worktree cleanup while commit objects remain reachable).
// External diff drivers, textconv filters, and binary dumps are disabled, and
// sensitive paths (including either side of renames/copies) are omitted.
func (m Manager) InspectRevisionRangePatch(
	ctx context.Context,
	projectRoot, expectedRepoCommonDir, baseRev, headRev string,
	maxBytes int,
) domain.RequestDiffPatch {
	if maxBytes <= 0 || maxBytes > defaultDiffPatchMaxBytes {
		maxBytes = defaultDiffPatchMaxBytes
	}
	out := domain.RequestDiffPatch{
		BaseRevision: baseRev,
		HeadRevision: headRev,
		Range:        baseRev + ".." + headRev,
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

	rawStatus, _, err := gitRun(ctx, defaultGitTimeout, projectRoot, true,
		"-c", "core.quotePath=true",
		"diff", "--name-status", "-z", "-M", "-C", baseRev+".."+headRev,
	)
	if err != nil {
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	safePaths, hiddenCount, totalChanged := filterSafeDiffNameStatusPaths(rawStatus)
	out.ChangedFiles = totalChanged
	out.HiddenCount = hiddenCount
	out.Available = true
	if len(safePaths) == 0 {
		return out
	}

	patchArgs := []string{
		"-c", "core.quotePath=true",
		"-c", "diff.external=",
		"-c", "diff.mnemonicPrefix=false",
		"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "--patch",
		baseRev + ".." + headRev, "--",
	}
	patchArgs = append(patchArgs, safePaths...)
	rawPatch, truncated, err := runBoundedReadOnlyGitDiff(ctx, defaultGitTimeout, projectRoot, maxBytes, patchArgs...)
	if err != nil {
		out.Available = false
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	out.Patch = sanitizeDiffPatchText(rawPatch)
	out.Truncated = truncated
	return out
}

func filterSafeDiffNameStatusPaths(raw []byte) (safe []string, hiddenCount, totalChanged int) {
	tokens := bytes.Split(raw, []byte{0})
	seen := make(map[string]bool)
	for i := 0; i < len(tokens); {
		if len(tokens[i]) == 0 {
			i++
			continue
		}
		status := string(tokens[i])
		i++
		if strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C") {
			if i+1 >= len(tokens) {
				break
			}
			oldP, newP := string(tokens[i]), string(tokens[i+1])
			i += 2
			totalChanged++
			if !isSafeActivityPath(oldP) || !isSafeActivityPath(newP) {
				hiddenCount++
				continue
			}
			for _, p := range []string{oldP, newP} {
				if !seen[p] {
					seen[p] = true
					safe = append(safe, p)
				}
			}
			continue
		}
		if i >= len(tokens) {
			break
		}
		fileP := string(tokens[i])
		i++
		totalChanged++
		if !isSafeActivityPath(fileP) {
			hiddenCount++
			continue
		}
		if !seen[fileP] {
			seen[fileP] = true
			safe = append(safe, fileP)
		}
	}
	return safe, hiddenCount, totalChanged
}

func runBoundedReadOnlyGitDiff(ctx context.Context, timeout time.Duration, repoDir string, maxBytes int, args ...string) ([]byte, bool, error) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return nil, false, err
	}
	gCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	fullArgs := append([]string{"-C", repoDir}, args...)
	// #nosec G204 -- gitBin is resolved via local.ResolveTrustedGitBinary with fixed read-only flags.
	cmd := exec.CommandContext(gCtx, gitBin, fullArgs...)
	cmd.Env = []string{
		"PATH=" + local.TrustedSystemPATH,
		"HOME=" + os.DevNull,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_EXTERNAL_DIFF=",
		"GIT_DIFF_OPTS=",
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	limited := io.LimitReader(stdout, int64(maxBytes)+1)
	buf, readErr := io.ReadAll(limited)
	truncated := len(buf) > maxBytes
	if truncated {
		buf = buf[:maxBytes]
		// Drain remaining output or kill cleanly so Wait does not hang on full pipe.
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, false, readErr
	}
	if !truncated && waitErr != nil {
		return nil, false, waitErr
	}
	return trimValidUTF8Suffix(buf), truncated, nil
}

func trimValidUTF8Suffix(b []byte) []byte {
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return b
}

func sanitizeDiffPatchText(raw []byte) string {
	var b strings.Builder
	b.Grow(len(raw))
	for len(raw) > 0 {
		r, sz := utf8.DecodeRune(raw)
		raw = raw[sz:]
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\r':
			// Normalize CRLF without leaving raw carriage returns that overwrite terminal lines.
		case r == 0x1b:
			b.WriteString(`\x1b`)
		case r < 0x20 || (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
