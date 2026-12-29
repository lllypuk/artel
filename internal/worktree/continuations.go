package worktree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

	rawStatus, statusStderr, err := runBoundedReadOnlyGitNameStatus(ctx, defaultGitTimeout, projectRoot,
		"-c", "core.quotePath=true",
		"-c", "core.fsmonitor=false",
		"-c", "diff.renameLimit=5000",
		"diff", "--name-status", "-z", "-M", "-C", "--find-copies-harder", baseRev+".."+headRev,
	)
	if err != nil || strings.Contains(strings.ToLower(statusStderr), "inexact rename detection was skipped") {
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	safePaths, hiddenPaths, hiddenCount, totalChanged := filterSafeDiffNameStatusPaths(rawStatus)
	out.ChangedFiles = totalChanged
	out.HiddenCount = hiddenCount
	out.Available = true
	if len(safePaths) == 0 {
		return out
	}

	patchArgs := []string{
		"-c", "core.quotePath=true",
		"-c", "core.fsmonitor=false",
		"-c", "diff.external=",
		"-c", "diff.mnemonicPrefix=false",
		"diff", "--no-ext-diff", "--no-textconv", "--no-color", "--no-renames", "--patch",
		baseRev + ".." + headRev, "--",
	}
	for _, p := range safePaths {
		patchArgs = append(patchArgs, ":(literal)"+p)
	}
	for _, h := range hiddenPaths {
		patchArgs = append(patchArgs, ":(literal,exclude)"+h)
	}
	patchText, truncated, err := runBoundedReadOnlyGitDiff(ctx, defaultGitTimeout, projectRoot, maxBytes, patchArgs...)
	if err != nil {
		out.Available = false
		out.UnavailableReason = "diff_unavailable"
		return out
	}
	out.Patch = patchText
	out.Truncated = truncated
	return out
}

func filterSafeDiffNameStatusPaths(raw []byte) (safe, hidden []string, hiddenCount, totalChanged int) {
	tokens := bytes.Split(raw, []byte{0})
	seenSafe := make(map[string]bool)
	seenHidden := make(map[string]bool)
	addSafe := func(p string) {
		if !seenSafe[p] {
			seenSafe[p] = true
			safe = append(safe, p)
		}
	}
	addHidden := func(p string) {
		if !seenHidden[p] {
			seenHidden[p] = true
			hidden = append(hidden, p)
		}
	}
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
				addHidden(oldP)
				addHidden(newP)
				continue
			}
			addSafe(oldP)
			addSafe(newP)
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
			addHidden(fileP)
			continue
		}
		addSafe(fileP)
	}
	return safe, hidden, hiddenCount, totalChanged
}

func runBoundedReadOnlyGitNameStatus(ctx context.Context, timeout time.Duration, repoDir string, args ...string) ([]byte, string, error) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return nil, "", err
	}
	gCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := gitCommandWith(gCtx, gitBin, local.TrustedSystemPATH, repoDir, true, args...)
	cmd.Env = append(cmd.Env,
		"GIT_EXTERNAL_DIFF=",
		"GIT_DIFF_OPTS=",
	)
	var stdout bytes.Buffer
	stderrLim := &cappedBuffer{max: 4096}
	cmd.Stdout = &stdout
	cmd.Stderr = stderrLim
	if err := cmd.Run(); err != nil {
		return nil, stderrLim.buf.String(), err
	}
	return stdout.Bytes(), stderrLim.buf.String(), nil
}

type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = c.buf.Write(p[:rem])
		} else {
			_, _ = c.buf.Write(p)
		}
	}
	return len(p), nil
}

func runBoundedReadOnlyGitDiff(ctx context.Context, timeout time.Duration, repoDir string, maxBytes int, args ...string) (string, bool, error) {
	gitBin, err := local.ResolveTrustedGitBinary()
	if err != nil {
		return "", false, err
	}
	gCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := gitCommandWith(gCtx, gitBin, local.TrustedSystemPATH, repoDir, true, args...)
	cmd.Env = append(cmd.Env,
		"GIT_EXTERNAL_DIFF=",
		"GIT_DIFF_OPTS=",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", false, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	patchText, truncated, readErr := sanitizeAndCapDiffStream(stdout, maxBytes)
	if truncated {
		cancel()
		_ = stdout.Close()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return "", false, readErr
	}
	if !truncated && waitErr != nil {
		return "", false, waitErr
	}
	return patchText, truncated, nil
}

func sanitizeAndCapDiffStream(r io.Reader, maxBytes int) (string, bool, error) {
	br := bufio.NewReaderSize(r, 8192)
	var b strings.Builder
	var scratch [4]byte
	for {
		first, err := br.ReadByte()
		if errors.Is(err, io.EOF) {
			return b.String(), false, nil
		}
		if err != nil {
			return "", false, err
		}
		piece, rErr := nextSanitizedDiffPiece(br, first, &scratch)
		if rErr != nil {
			return "", false, rErr
		}
		if len(piece) == 0 {
			continue
		}
		if b.Len()+len(piece) > maxBytes {
			return b.String(), true, nil
		}
		b.WriteString(piece)
	}
}

func nextSanitizedDiffPiece(br *bufio.Reader, first byte, scratch *[4]byte) (string, error) {
	if first < utf8.RuneSelf {
		return sanitizeDiffByte(first), nil
	}
	_ = br.UnreadByte()
	peeked, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) && len(peeked) == 0 {
		return "", err
	}
	r, sz := utf8.DecodeRune(peeked)
	if r == utf8.RuneError && sz == 1 {
		rawByte, bErr := br.ReadByte()
		if bErr != nil {
			return "", bErr
		}
		return fmt.Sprintf(`\x%02x`, rawByte), nil
	}
	if _, dErr := br.Discard(sz); dErr != nil {
		return "", dErr
	}
	if (r >= 0x7f && r <= 0x9f) || unicode.Is(unicode.Cf, r) {
		return fmt.Sprintf(`\u%04x`, r), nil
	}
	n := utf8.EncodeRune(scratch[:], r)
	return string(scratch[:n]), nil
}

func sanitizeDiffByte(c byte) string {
	switch {
	case c == '\r':
		return ""
	case c == '\n' || c == '\t':
		return string(c)
	case c == 0x1b:
		return `\x1b`
	case c < 0x20 || c == 0x7f:
		return fmt.Sprintf(`\u%04x`, c)
	default:
		return string(c)
	}
}
