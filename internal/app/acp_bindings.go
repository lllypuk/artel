package app

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

const defaultRepoInspectTimeout = 2 * time.Second

var (
	repoInspectHookMu     sync.RWMutex
	repoInspectTimeout    = defaultRepoInspectTimeout
	inspectRepoIdentityFn = worktree.InspectRepoIdentity
)

func currentRepoInspector() (func(context.Context, string) (worktree.RepoIdentity, error), time.Duration) {
	repoInspectHookMu.RLock()
	fn := inspectRepoIdentityFn
	timeout := repoInspectTimeout
	repoInspectHookMu.RUnlock()
	if fn == nil {
		fn = worktree.InspectRepoIdentity
	}
	if timeout <= 0 {
		timeout = defaultRepoInspectTimeout
	}
	return fn, timeout
}

func boundedRepoInspectBudget(ctx context.Context, perTimeout time.Duration) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	budget := perTimeout
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0, context.DeadlineExceeded
		}
		if maxBudget := rem * 2 / 3; maxBudget < budget {
			budget = maxBudget
		}
		if budget <= 0 {
			budget = time.Millisecond
		}
	}
	return budget, nil
}

type repoInspectOutcome struct {
	repo worktree.RepoIdentity
	err  error
}

func inspectRepoIdentitiesConcurrent(ctx context.Context, roots []string) (map[string]repoInspectOutcome, error) {
	fn, perTimeout := currentRepoInspector()
	return inspectRepoBatch(ctx, roots, fn, perTimeout)
}

// Full refresh (including receipt replay) and recovery must agree on
// which slow repositories can be activated. The outer refresh deadline
// still reserves a third of its remaining time for publication.
func inspectBindingRepositories(ctx context.Context, roots []string) (map[string]repoInspectOutcome, error) {
	inspect, timeout := currentRepoInspector()
	return inspectRepoBatch(ctx, roots, inspect, 2*timeout)
}

func inspectRepoBatch(ctx context.Context, roots []string, fn func(context.Context, string) (worktree.RepoIdentity, error), perTimeout time.Duration) (map[string]repoInspectOutcome, error) {
	seen := make(map[string]struct{}, len(roots))
	unique := make([]string, 0, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		if _, dup := seen[root]; dup {
			continue
		}
		seen[root] = struct{}{}
		unique = append(unique, root)
	}
	if len(unique) == 0 {
		return map[string]repoInspectOutcome{}, ctx.Err()
	}
	budget, err := boundedRepoInspectBudget(ctx, perTimeout)
	if err != nil {
		return nil, err
	}
	batchCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	outcomes := make([]repoInspectOutcome, len(unique))
	var wg sync.WaitGroup
	for i, root := range unique {
		wg.Go(func() {
			repo, inspectErr := fn(batchCtx, root)
			outcomes[i] = repoInspectOutcome{repo: repo, err: inspectErr}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	results := make(map[string]repoInspectOutcome, len(unique))
	for i, root := range unique {
		results[root] = outcomes[i]
	}
	return results, nil
}

// ResolveACPConfig loads all registered projects and durable ACP bindings in
// one consistent SQLite transaction, verifies every binding against base's
// trusted named profile catalog, and checks every bound project's live Git
// common directory and object format. Missing/modified profiles or mismatched
// repository identities fail closed per project without silent substitution.
func ResolveACPConfig(ctx context.Context, db *store.Store, base acp.Config) (acp.ResolvedConfig, error) {
	resolved, _, _, _, err := resolveACPConfigWithRepoDirs(ctx, db, base)
	return resolved, err
}

func resolveACPConfigWithRepoDirs(
	ctx context.Context,
	db *store.Store,
	base acp.Config,
) (acp.ResolvedConfig, map[string]string, map[string]string, map[string]string, error) {
	if db == nil {
		return acp.ResolveBindings(base, nil, nil), map[string]string{}, map[string]string{}, map[string]string{}, nil
	}
	projects, bindings, err := db.ListProjectsWithACPBindings(ctx)
	if err != nil {
		return acp.ResolvedConfig{}, nil, nil, nil, err
	}
	byID := make(map[string]domain.Project, len(projects))
	projectRoots := make(map[string]string, len(projects))
	for _, p := range projects {
		byID[p.ID] = p
		if !p.Archived && p.RootPath != "" {
			projectRoots[p.ID] = p.RootPath
		}
	}
	resolved := acp.ResolveBindings(base, byID, bindings)
	projectRepoDirs := make(map[string]string, len(projects))
	workspaceRepoDirs := make(map[string]string, len(projects))

	// Inspect all bound and active non-archived project roots concurrently
	// under a shared bounded sub-budget so one or many hung Git repositories
	// fail closed locally without exhausting the overall refresh deadline or
	// blocking healthy neighbors.
	boundCopy := maps.Clone(resolved.BoundProjects)
	roots := make([]string, 0, len(boundCopy)+len(projects))
	for _, b := range boundCopy {
		roots = append(roots, b.CanonicalRoot)
	}
	for _, p := range projects {
		if !p.Archived && p.RootPath != "" {
			roots = append(roots, p.RootPath)
		}
	}
	inspected, err := inspectBindingRepositories(ctx, roots)
	if err != nil {
		return acp.ResolvedConfig{}, nil, nil, nil, err
	}

	verifyBoundRepoIdentities(&resolved, boundCopy, inspected, projectRoots, projectRepoDirs, workspaceRepoDirs)
	populateRemainingProjectRepoDirs(projects, inspected, projectRoots, projectRepoDirs, workspaceRepoDirs)

	return resolved, projectRoots, projectRepoDirs, workspaceRepoDirs, nil
}

func verifyBoundRepoIdentities(
	resolved *acp.ResolvedConfig,
	boundCopy map[string]domain.ProjectACPBinding,
	inspected map[string]repoInspectOutcome,
	projectRoots map[string]string,
	projectRepoDirs map[string]string,
	workspaceRepoDirs map[string]string,
) {
	// Verify actual Git common dir and object format for every bound project;
	// path equality alone is not sufficient.
	for id, b := range boundCopy {
		res := inspected[b.CanonicalRoot]
		if res.err != nil {
			if resolved.PendingIdentity == nil {
				resolved.PendingIdentity = make(map[string]domain.ProjectACPBinding)
			}
			resolved.PendingIdentity[id] = b
			delete(resolved.Config.Projects, id)
			delete(resolved.BoundProjects, id)
			resolved.BindingIssues[id] = append(resolved.BindingIssues[id], acp.BindingIssue{
				Code:    acp.BindingIssueRepoIdentityUnavailable,
				Message: "bound project Git repository identity could not be verified",
			})
			continue
		}
		repo := res.repo
		var issues []acp.BindingIssue
		if repo.CommonDir != b.RepoCommonDir {
			issues = append(issues, acp.BindingIssue{
				Code:    acp.BindingIssueRepoCommonDirMismatch,
				Message: "bound project Git common directory does not match stored binding",
			})
		}
		if b.ObjectFormat != "" && repo.ObjectFormat != b.ObjectFormat {
			issues = append(issues, acp.BindingIssue{
				Code:    acp.BindingIssueObjectFormatMismatch,
				Message: "bound project Git object format does not match stored binding",
			})
		}
		if len(issues) > 0 {
			delete(resolved.Config.Projects, id)
			delete(resolved.BoundProjects, id)
			resolved.BindingIssues[id] = append(resolved.BindingIssues[id], issues...)
			continue
		}
		projectRoots[id] = b.CanonicalRoot
		projectRepoDirs[id] = repo.CommonDir
		workspaceRepoDirs[b.CanonicalRoot] = repo.CommonDir
	}
}

func populateRemainingProjectRepoDirs(
	projects []domain.Project,
	inspected map[string]repoInspectOutcome,
	projectRoots map[string]string,
	projectRepoDirs map[string]string,
	workspaceRepoDirs map[string]string,
) {
	// Discover canonical Git common dirs for static and other non-archived
	// projects so linked worktrees sharing one Git database share one limit.
	for _, p := range projects {
		if p.Archived || p.RootPath == "" {
			continue
		}
		if _, done := projectRepoDirs[p.ID]; done {
			continue
		}
		if existing, ok := workspaceRepoDirs[p.RootPath]; ok {
			projectRoots[p.ID] = p.RootPath
			projectRepoDirs[p.ID] = existing
			continue
		}
		res := inspected[p.RootPath]
		if res.err != nil {
			continue
		}
		projectRoots[p.ID] = p.RootPath
		projectRepoDirs[p.ID] = res.repo.CommonDir
		workspaceRepoDirs[p.RootPath] = res.repo.CommonDir
	}
}

func verifyLiveBoundRepo(ctx context.Context, projectRoot string, binding domain.ProjectACPBinding) (worktree.RepoIdentity, bool, error) {
	fn, _ := currentRepoInspector()
	repo, err := fn(ctx, projectRoot)
	if err != nil {
		return worktree.RepoIdentity{}, false, err
	}
	if repo.CommonDir != binding.RepoCommonDir {
		return repo, false, nil
	}
	if binding.ObjectFormat != "" && repo.ObjectFormat != binding.ObjectFormat {
		return repo, false, nil
	}
	return repo, true, nil
}
