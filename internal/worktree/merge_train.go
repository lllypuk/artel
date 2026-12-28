package worktree

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lllypuk/artel/internal/domain"
)

// MergeTrainRepoIdentity captures the verified local Git common directory and
// canonical queue key so linked worktrees AND separate clones sharing the same
// origin upstream share one sequential merge train queue.
type MergeTrainRepoIdentity struct {
	CommonDir    string
	ObjectFormat string
	QueueKey     string
}

var originLookupGitRun = gitRun

// InspectMergeTrainRepoIdentity inspects projectRoot read-only and computes a
// privacy-safe canonical QueueKey. When an origin remote is configured (e.g.,
// a shared bare repository or remote URL across two clones), its canonical
// identity anchors QueueKey so two clones of one repo share one queue;
// otherwise commonDir is used so linked worktrees share one queue.
func InspectMergeTrainRepoIdentity(ctx context.Context, projectRoot string) (MergeTrainRepoIdentity, error) {
	id, err := InspectRepoIdentity(ctx, projectRoot)
	if err != nil {
		return MergeTrainRepoIdentity{}, err
	}
	queueSeed := "common:" + id.CommonDir
	out, code, runErr := originLookupGitRun(ctx, defaultGitTimeout, projectRoot, true, "remote", "get-url", "origin")
	switch {
	case runErr == nil && code == 0:
		if raw := strings.TrimSpace(string(out)); raw != "" {
			canonOrigin, canonErr := canonicalOriginIdentity(ctx, projectRoot, raw)
			if canonErr != nil {
				return MergeTrainRepoIdentity{}, canonErr
			}
			queueSeed = "origin:" + canonOrigin
		}
	case code == 2:
		absent, checkErr := confirmOriginRemoteAbsent(ctx, projectRoot)
		if checkErr != nil {
			return MergeTrainRepoIdentity{}, checkErr
		}
		if !absent {
			return MergeTrainRepoIdentity{}, runErr
		}
	default:
		return MergeTrainRepoIdentity{}, runErr
	}
	return MergeTrainRepoIdentity{
		CommonDir:    id.CommonDir,
		ObjectFormat: id.ObjectFormat,
		QueueKey:     domain.CanonicalRepoQueueKey(queueSeed),
	}, nil
}

func confirmOriginRemoteAbsent(ctx context.Context, projectRoot string) (bool, error) {
	out, code, err := originLookupGitRun(ctx, defaultGitTimeout, projectRoot, true, "remote")
	if err != nil || code != 0 {
		if err != nil {
			return false, err
		}
		return false, fmt.Errorf("git remote failed with exit code %d", code)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.TrimSpace(line) == "origin" {
			return false, nil
		}
	}
	return true, nil
}

func isLocalFileOriginHost(rawHost string) bool {
	host := strings.TrimSpace(rawHost)
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil && addr.IsLoopback() {
		return true
	}
	return false
}

func expandHomeOriginPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func canonicalOriginIdentity(ctx context.Context, projectRoot, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(trimmed), "file://") {
		if u, err := url.Parse(trimmed); err == nil && isLocalFileOriginHost(u.Hostname()) && u.Path != "" {
			return canonicalLocalOriginPath(ctx, projectRoot, u.Path)
		}
	}
	if strings.Contains(trimmed, "://") {
		if norm, ok := canonicalNetworkOriginURL(trimmed); ok {
			return norm, nil
		}
		trimmed = strings.TrimSuffix(trimmed, "/")
		return strings.TrimSuffix(trimmed, ".git"), nil
	}
	// Normalize SCP-style SSH remotes (e.g. git@Host.Example:org/repo.git)
	// consistently with ssh://host.example/org/repo.
	if !strings.HasPrefix(trimmed, "/") && !strings.HasPrefix(trimmed, ".") && !strings.HasPrefix(trimmed, "~") && strings.Contains(trimmed, ":") {
		if norm, ok := canonicalSCPOrigin(trimmed); ok {
			return norm, nil
		}
		trimmed = strings.TrimSuffix(trimmed, "/")
		return strings.TrimSuffix(trimmed, ".git"), nil
	}
	return canonicalLocalOriginPath(ctx, projectRoot, trimmed)
}

func isCanonicalGitNetworkScheme(scheme string) bool {
	return scheme == "https" || scheme == "http" || scheme == "ssh" || scheme == "git"
}

func isDefaultGitSchemePort(scheme, port string) bool {
	return (scheme == "https" && port == "443") ||
		(scheme == "http" && port == "80") ||
		(scheme == "ssh" && port == "22") ||
		(scheme == "git" && port == "9418")
}

func canonicalGitHost(rawHost string) string {
	if addr, err := netip.ParseAddr(rawHost); err == nil {
		return addr.String()
	}
	return strings.ToLower(rawHost)
}

func canonicalGitPort(scheme, rawPort string) string {
	if rawPort == "" {
		return ""
	}
	port := rawPort
	if portNum, err := strconv.ParseUint(rawPort, 10, 16); err == nil && portNum > 0 {
		port = strconv.FormatUint(portNum, 10)
	}
	if isDefaultGitSchemePort(scheme, port) {
		return ""
	}
	return port
}

func canonicalNetworkOriginURL(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "git+ssh" || scheme == "ssh+git" {
		scheme = "ssh"
	}
	host := canonicalGitHost(u.Hostname())
	port := canonicalGitPort(scheme, u.Port())
	hostPort := host
	if port != "" {
		hostPort = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		hostPort = "[" + host + "]"
	}
	path := "/" + strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git"), "/")
	if isCanonicalGitNetworkScheme(scheme) {
		return "remote://" + hostPort + path, true
	}
	return scheme + "://" + hostPort + path, true
}

func canonicalSCPOrigin(raw string) (string, bool) {
	var left, right string
	var ok bool
	if strings.Contains(raw, "]:") {
		left, right, ok = strings.Cut(raw, "]:")
		if ok {
			left += "]"
		}
	} else {
		left, right, ok = strings.Cut(raw, ":")
	}
	if !ok || left == "" || right == "" || strings.Contains(left, "/") {
		return "", false
	}
	host := left
	if _, afterAt, hasAt := strings.Cut(left, "@"); hasAt {
		host = afterAt
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return "", false
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = "[" + canonicalGitHost(host[1:len(host)-1]) + "]"
	} else {
		host = canonicalGitHost(host)
	}
	path := "/" + strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(right, "/"), ".git"), "/")
	return "remote://" + host + path, true
}

func resolveLocalGitCommonDir(ctx context.Context, p string) (string, bool, error) {
	candidates := []string{p}
	if info, err := os.Stat(p); err == nil && info.IsDir() {
		candidates = append(candidates, filepath.Join(p, ".git"))
	}
	if !strings.HasSuffix(p, ".git") {
		candidates = append(candidates, p+".git")
	}
	for _, cand := range candidates {
		gitDir := filepath.Clean(cand)
		if resolved, rErr := filepath.EvalSymlinks(gitDir); rErr == nil {
			gitDir = filepath.Clean(resolved)
		}
		if _, statErr := os.Stat(gitDir); statErr != nil {
			continue
		}
		out, code, gErr := originLookupGitRun(ctx, defaultGitTimeout, filepath.Dir(gitDir), true, "--git-dir="+gitDir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if gErr != nil {
			if ctx.Err() != nil || code < 0 {
				return "", false, gErr
			}
			continue
		}
		if code != 0 {
			continue
		}
		common := strings.TrimSpace(string(out))
		if common == "" {
			continue
		}
		common = filepath.Clean(common)
		if resolved, rErr := filepath.EvalSymlinks(common); rErr == nil {
			common = filepath.Clean(resolved)
		}
		return strings.TrimSuffix(common, "/"), true, nil
	}
	return "", false, nil
}

func canonicalLocalOriginPath(ctx context.Context, projectRoot, p string) (string, error) {
	p = expandHomeOriginPath(p)
	if !filepath.IsAbs(p) {
		p = filepath.Join(projectRoot, p)
	}
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = filepath.Clean(resolved)
	}
	common, ok, err := resolveLocalGitCommonDir(ctx, p)
	if err != nil {
		return "", err
	}
	if ok {
		return common, nil
	}
	return strings.TrimSuffix(p, "/"), nil
}

// AssembleMergeTrainCandidateInput describes isolated candidate assembly onto
// either the live local target branch or an explicitly supplied base revision
// (for example fetched from a bare/remote target without touching the owner's
// local target branch checkout).
type AssembleMergeTrainCandidateInput struct {
	ProjectRoot              string
	ExpectedRepoCommonDir    string
	TargetBranch             string
	DeliveryBranch           string
	ExplicitBaseRevision     string
	ExpectedPreviousRevision string
	Member                   DeliverySourceMember
	SavePublishIntent        func(prevRev, targetRev string) error
	ClearPublishIntent       func(prevRev, targetRev string) error
}

// ReadMergeTrainTargetHead returns the live SHA of refs/heads/<targetBranch>
// after verifying the pinned repository identity.
func (m Manager) ReadMergeTrainTargetHead(ctx context.Context, projectRoot, expectedCommonDir, targetBranch string) (string, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return "", fmt.Errorf("%w: valid target branch required", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, nil)
	if err != nil {
		return "", err
	}
	rev, exists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, targetBranch, repo.objectFormat)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("%w: target branch %s not found", ErrInvalidRepository, targetBranch)
	}
	return rev, nil
}

// FetchRemoteBranchIntoObjectDB fetches a remote target branch into FETCH_HEAD
// (without updating any local refs/heads/* branch or working tree) so commits
// pushed by other authors or clones are present in projectRoot's object store.
func (m Manager) FetchRemoteBranchIntoObjectDB(ctx context.Context, projectRoot, expectedCommonDir, remote, targetBranch string) (string, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) || strings.TrimSpace(remote) == "" {
		return "", fmt.Errorf("%w: valid remote and target branch required", ErrInvalidInput)
	}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, nil)
	if err != nil {
		return "", err
	}
	// Probe remote ref existence first: exit code 2 confirms the target branch
	// does not exist on the remote (permanent error), whereas other failures
	// (e.g., transient network outage) stay retryable.
	if _, lsCode, lsErr := gitRun(ctx, defaultGitTimeout, projectRoot, true, "ls-remote", "--exit-code", "--", remote, "refs/heads/"+targetBranch); lsErr != nil {
		if lsCode == 2 {
			return "", fmt.Errorf("%w: remote target branch %s not found on %s", ErrInvalidRepository, targetBranch, remote)
		}
		return "", gitFailure(lsErr, fmt.Errorf("transient failure inspecting remote %s target branch %s", remote, targetBranch))
	}
	if _, _, err := gitRun(ctx, defaultGitTimeout, projectRoot, false, "fetch", "--no-tags", "--no-prune", "--refmap=", "--", remote, "refs/heads/"+targetBranch); err != nil {
		return "", gitFailure(err, fmt.Errorf("failed to fetch target branch %s from %s", targetBranch, remote))
	}
	out, _, err := gitRun(ctx, defaultGitTimeout, projectRoot, true, "rev-parse", "--verify", "FETCH_HEAD^{commit}")
	if err != nil {
		return "", gitFailure(err, fmt.Errorf("%w: fetched target branch commit unavailable", ErrInvalidRepository))
	}
	rev := strings.TrimSpace(string(out))
	if !validSHAForFormat(rev, repo.objectFormat) {
		return "", fmt.Errorf("%w: invalid fetched target commit", ErrInvalidRepository)
	}
	return rev, nil
}

// AssembleMergeTrainCandidate assembles one task's verified diff onto the exact
// target base revision (either ExplicitBaseRevision when set, or live local
// refs/heads/<TargetBranch>) inside an isolated temporary detached worktree and
// atomically publishes refs/heads/<DeliveryBranch>. It never mutates the
// owner's working tree, refs/heads/<TargetBranch>, or artel/request/<id>.
func (m Manager) AssembleMergeTrainCandidate(
	ctx context.Context,
	in AssembleMergeTrainCandidateInput,
	commit func(AssembleDeliveryUnitResult) error,
) (AssembleDeliveryUnitResult, error) {
	if in.ExplicitBaseRevision == "" {
		return m.AssembleDeliveryUnit(ctx, AssembleDeliveryUnitInput{
			ProjectRoot:              in.ProjectRoot,
			ExpectedRepoCommonDir:    in.ExpectedRepoCommonDir,
			TargetBranch:             in.TargetBranch,
			DeliveryBranch:           in.DeliveryBranch,
			ExpectedPreviousRevision: in.ExpectedPreviousRevision,
			Members:                  []DeliverySourceMember{in.Member},
			SavePublishIntent:        in.SavePublishIntent,
			ClearPublishIntent:       in.ClearPublishIntent,
		}, commit)
	}
	return m.assembleCandidateOnExplicitBase(ctx, in, commit)
}

func (m Manager) assembleCandidateOnExplicitBase(
	ctx context.Context,
	in AssembleMergeTrainCandidateInput,
	commit func(AssembleDeliveryUnitResult) error,
) (AssembleDeliveryUnitResult, error) {
	if err := validateDeliveryBranchPair(in.TargetBranch, in.DeliveryBranch); err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	members := []DeliverySourceMember{in.Member}
	repo, err := verifyPinnedRepoIdentity(ctx, in.ProjectRoot, in.ExpectedRepoCommonDir, members)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if !validSHAForFormat(in.ExplicitBaseRevision, repo.objectFormat) {
		return AssembleDeliveryUnitResult{}, fmt.Errorf("%w: invalid explicit base revision", ErrInvalidInput)
	}
	if err := verifyCommitExists(ctx, in.ProjectRoot, in.ExplicitBaseRevision); err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if err := checkDeliveryBranchAvailable(ctx, in.ProjectRoot, in.DeliveryBranch); err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	prevBranchRev, prevBranchExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, in.ProjectRoot, in.DeliveryBranch, repo.objectFormat)
	if err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if err := verifyDeliveryBranchOwnership(in.DeliveryBranch, in.ExpectedPreviousRevision, prevBranchRev, prevBranchExists, repo.objectFormat); err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	if err := m.validateDeliveryMembers(ctx, in.ProjectRoot, repo.commonDir, members); err != nil {
		return AssembleDeliveryUnitResult{}, err
	}
	asmIn := AssembleDeliveryUnitInput{
		ProjectRoot:           in.ProjectRoot,
		ExpectedRepoCommonDir: in.ExpectedRepoCommonDir,
		TargetBranch:          in.TargetBranch,
		DeliveryBranch:        in.DeliveryBranch,
		Members:               members,
		SavePublishIntent:     in.SavePublishIntent,
		ClearPublishIntent:    in.ClearPublishIntent,
	}
	res, err := m.buildUnitRevision(ctx, asmIn, repo, in.ExplicitBaseRevision)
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
				return AssembleDeliveryUnitResult{}, gitFailure(err, fmt.Errorf("%w: cannot remove stale merge train branch %s after conflict", ErrBranchCollision, in.DeliveryBranch))
			}
		}
		return res, nil
	}
	return m.publishAndCommitCandidate(ctx, in, asmIn, repo, res, prevBranchRev, prevBranchExists, commit)
}

func (m Manager) publishAndCommitCandidate(
	ctx context.Context,
	in AssembleMergeTrainCandidateInput,
	asmIn AssembleDeliveryUnitInput,
	repo repoIdentity,
	res AssembleDeliveryUnitResult,
	prevBranchRev string,
	prevBranchExists bool,
	commit func(AssembleDeliveryUnitResult) error,
) (AssembleDeliveryUnitResult, error) {
	if in.SavePublishIntent != nil {
		if err := in.SavePublishIntent(prevBranchRev, res.AssembledRevision); err != nil {
			return AssembleDeliveryUnitResult{}, err
		}
	}
	if err := publishBranchRefAtomic(ctx, in.ProjectRoot, repo.objectFormat, in.DeliveryBranch, res.AssembledRevision, prevBranchRev, prevBranchExists); err != nil {
		m.maybeClearUnappliedPublishIntent(asmIn, repo.objectFormat, prevBranchRev, prevBranchExists, res.AssembledRevision)
		return AssembleDeliveryUnitResult{}, err
	}
	if commit != nil {
		if commitErr := commit(res); commitErr != nil {
			if rbErr := rollbackBranchRef(in.ProjectRoot, in.DeliveryBranch, res.AssembledRevision, prevBranchRev, prevBranchExists); rbErr == nil && in.ClearPublishIntent != nil {
				_ = in.ClearPublishIntent(prevBranchRev, res.AssembledRevision)
			}
			return AssembleDeliveryUnitResult{}, commitErr
		}
	}
	return res, nil
}

// VerifyMergeTrainCandidate validates that DeliveryBranch points to
// expectedHead, strictly descends from expectedBase, and that the pinned
// repository identity and member request provenance still match.
func (m Manager) VerifyMergeTrainCandidate(
	ctx context.Context,
	projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead string,
	member DeliverySourceMember,
	checkLocalTargetBranch bool,
) (VerifiedDeliveryUnitGit, error) {
	if checkLocalTargetBranch {
		return m.VerifyDeliveryUnitWithBinding(ctx, projectRoot, expectedCommonDir, targetBranch, deliveryBranch, expectedBase, expectedHead, []DeliverySourceMember{member}, nil)
	}
	if err := validateDeliveryBranchPair(targetBranch, deliveryBranch); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	members := []DeliverySourceMember{member}
	repo, err := verifyPinnedRepoIdentity(ctx, projectRoot, expectedCommonDir, members)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if !validSHAForFormat(expectedBase, repo.objectFormat) || !validSHAForFormat(expectedHead, repo.objectFormat) {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: invalid expected candidate revisions", ErrInvalidInput)
	}
	if err := m.validateDeliveryMembers(ctx, projectRoot, repo.commonDir, members); err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	delRev, delExists, err := lookupDirectBranchRef(ctx, defaultGitTimeout, projectRoot, deliveryBranch, repo.objectFormat)
	if err != nil {
		return VerifiedDeliveryUnitGit{}, err
	}
	if !delExists || delRev != expectedHead {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: delivery branch %s diverged from expected head", ErrRevisionMismatch, deliveryBranch)
	}
	if expectedBase == expectedHead {
		return VerifiedDeliveryUnitGit{}, fmt.Errorf("%w: assembled candidate has no commits after base", ErrRevisionMismatch)
	}
	if err := verifyStrictAncestor(ctx, projectRoot, expectedBase, expectedHead); err != nil {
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

func verifyCommitExists(ctx context.Context, projectRoot, rev string) error {
	if _, _, err := gitRun(ctx, defaultGitTimeout, projectRoot, true, "cat-file", "-e", rev+"^{commit}"); err != nil {
		return gitFailure(err, fmt.Errorf("%w: base commit %s not found", ErrInvalidRepository, rev))
	}
	return nil
}

func verifyStrictAncestor(ctx context.Context, projectRoot, ancestor, descendant string) error {
	if _, code, err := gitRun(ctx, defaultGitTimeout, projectRoot, true, "merge-base", "--is-ancestor", ancestor, descendant); err != nil || code != 0 {
		return gitFailure(err, fmt.Errorf("%w: assembled head does not descend from verified base", ErrRevisionMismatch))
	}
	return nil
}

// resolveMergeTrainPredecessorBase picks a commit in projectRoot that contains
// every merged merge-train predecessor revision by Git ancestry, fetching the
// queued target branch (and falling back to origin) read-only when any
// predecessor object is not yet present locally.
func resolveMergeTrainPredecessorBase(ctx context.Context, projectRoot, objectFormat, targetBranch string, preds []string) (string, error) {
	if len(preds) == 0 {
		return "", fmt.Errorf("%w: empty merge train predecessor list", ErrInvalidInput)
	}
	if err := ensureCommitsAvailable(ctx, projectRoot, objectFormat, targetBranch, preds); err != nil {
		return "", err
	}
	if len(preds) == 1 {
		return preds[0], nil
	}
	for _, cand := range preds {
		containsAll, err := commitContainsAllAncestors(ctx, projectRoot, cand, preds)
		if err != nil {
			return "", err
		}
		if containsAll {
			return cand, nil
		}
	}
	if head, err := resolveHeadCommit(ctx, defaultGitTimeout, projectRoot, objectFormat); err == nil {
		if containsAll, ancErr := commitContainsAllAncestors(ctx, projectRoot, head, preds); ancErr == nil && containsAll {
			return head, nil
		}
	}
	return "", fmt.Errorf("%w: no Git commit contains all merged merge train predecessors", ErrAncestryViolation)
}

func listRemoteHeadRefs(ctx context.Context, projectRoot, remote string) []string {
	out, code, err := gitRun(ctx, defaultGitTimeout, projectRoot, true, "ls-remote", "--heads", "--", remote)
	if err != nil || code != 0 {
		return nil
	}
	var refs []string
	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[1], "refs/heads/") {
			refs = append(refs, fields[1])
		}
	}
	return refs
}

func fetchMissingPredecessorFromOrigin(ctx context.Context, projectRoot, objectFormat, targetBranch, rev string) (bool, error) {
	if domain.ValidDeliveryBranchName(targetBranch) {
		if _, code, fErr := gitRun(ctx, defaultGitTimeout, projectRoot, false, "fetch", "--no-tags", "--no-prune", "--quiet", "--refmap=", "--", "origin", "refs/heads/"+targetBranch); fErr == nil && code == 0 {
			okCommit, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, rev, objectFormat)
			if err != nil || okCommit {
				return okCommit, err
			}
		}
	}
	refs := listRemoteHeadRefs(ctx, projectRoot, "origin")
	if len(refs) == 0 {
		return false, nil
	}
	args := make([]string, 0, len(refs)+8)
	args = append(args, "fetch", "--no-tags", "--no-prune", "--quiet", "--refmap=", "--", "origin")
	args = append(args, refs...)
	if _, code, fErr := gitRun(ctx, defaultGitTimeout, projectRoot, false, args...); fErr == nil && code == 0 {
		return isCommitObject(ctx, defaultGitTimeout, projectRoot, rev, objectFormat)
	}
	return false, nil
}

func ensureCommitsAvailable(ctx context.Context, projectRoot, objectFormat, targetBranch string, revs []string) error {
	fetched := false
	for _, rev := range revs {
		okCommit, err := isCommitObject(ctx, defaultGitTimeout, projectRoot, rev, objectFormat)
		if err != nil {
			return err
		}
		if !okCommit && !fetched {
			fetched = true
			okCommit, err = fetchMissingPredecessorFromOrigin(ctx, projectRoot, objectFormat, targetBranch, rev)
			if err != nil {
				return err
			}
		}
		if !okCommit {
			return fmt.Errorf("%w: pinned base commit %s unavailable", ErrInvalidRepository, rev)
		}
	}
	return nil
}

func commitContainsAllAncestors(ctx context.Context, projectRoot, candidate string, ancestors []string) (bool, error) {
	for _, anc := range ancestors {
		if anc == candidate {
			continue
		}
		ok, err := isAncestor(ctx, defaultGitTimeout, projectRoot, anc, candidate)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}
