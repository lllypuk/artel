package app

import (
	"context"
	"maps"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

// ResolveACPConfig loads all registered projects and durable ACP bindings in
// one consistent SQLite transaction, verifies every binding against base's
// trusted named profile catalog, and checks every bound project's live Git
// common directory and object format. Missing/modified profiles or mismatched
// repository identities fail closed per project without silent substitution.
func ResolveACPConfig(ctx context.Context, db *store.Store, base acp.Config) (acp.ResolvedConfig, error) {
	resolved, _, _, err := resolveACPConfigWithRepoDirs(ctx, db, base)
	return resolved, err
}

func resolveACPConfigWithRepoDirs(
	ctx context.Context,
	db *store.Store,
	base acp.Config,
) (acp.ResolvedConfig, map[string]string, map[string]string, error) {
	if db == nil {
		return acp.ResolveBindings(base, nil, nil), map[string]string{}, map[string]string{}, nil
	}
	projects, bindings, err := db.ListProjectsWithACPBindings(ctx)
	if err != nil {
		return acp.ResolvedConfig{}, nil, nil, err
	}
	byID := make(map[string]domain.Project, len(projects))
	for _, p := range projects {
		byID[p.ID] = p
	}
	resolved := acp.ResolveBindings(base, byID, bindings)
	projectRepoDirs := make(map[string]string, len(projects))
	workspaceRepoDirs := make(map[string]string, len(projects))

	// Verify actual Git common dir and object format for every bound project;
	// path equality alone is not sufficient.
	boundCopy := maps.Clone(resolved.BoundProjects)
	for id, b := range boundCopy {
		repo, repoErr := worktree.InspectRepoIdentity(ctx, b.CanonicalRoot)
		if repoErr != nil {
			if ctx.Err() != nil {
				return acp.ResolvedConfig{}, nil, nil, ctx.Err()
			}
			delete(resolved.Config.Projects, id)
			delete(resolved.BoundProjects, id)
			resolved.BindingIssues[id] = append(resolved.BindingIssues[id], acp.BindingIssue{
				Code:    acp.BindingIssueRepoIdentityUnavailable,
				Message: "bound project Git repository identity could not be verified",
			})
			continue
		}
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
		projectRepoDirs[id] = repo.CommonDir
		workspaceRepoDirs[b.CanonicalRoot] = repo.CommonDir
	}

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
			projectRepoDirs[p.ID] = existing
			continue
		}
		repo, repoErr := worktree.InspectRepoIdentity(ctx, p.RootPath)
		if repoErr != nil {
			if ctx.Err() != nil {
				return acp.ResolvedConfig{}, nil, nil, ctx.Err()
			}
			continue
		}
		projectRepoDirs[p.ID] = repo.CommonDir
		workspaceRepoDirs[p.RootPath] = repo.CommonDir
	}

	return resolved, projectRepoDirs, workspaceRepoDirs, nil
}

func verifyLiveBoundRepo(ctx context.Context, projectRoot string, binding domain.ProjectACPBinding) (worktree.RepoIdentity, bool, error) {
	repo, err := worktree.InspectRepoIdentity(ctx, projectRoot)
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
