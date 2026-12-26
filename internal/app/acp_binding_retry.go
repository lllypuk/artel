package app

import (
	"context"
	"maps"
	"time"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/domain"
)

// Only identity lookup failures are retried. Policy, root and identity
// mismatches still require an explicit change. No polling of healthy projects.
func unavailableBindingRoots(snap *ACPRuntimeSnapshot) map[string]string {
	roots := make(map[string]string, len(snap.Resolved.PendingIdentity))
	for id, b := range snap.Resolved.PendingIdentity {
		roots[id] = b.CanonicalRoot
	}
	return roots
}

func (r *ACPRuntime) retryUnavailableBindings(ctx context.Context) {
	if r.db == nil || !r.acpLoaded {
		return
	}
	const initial = 500 * time.Millisecond
	delay := initial
	for ctx.Err() == nil {
		changed := r.WaitChanged()
		snap := r.Snapshot()
		roots := unavailableBindingRoots(snap)
		if len(roots) == 0 {
			delay = initial
			select {
			case <-ctx.Done():
				return
			case <-changed:
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		probeCtx, cancel := context.WithTimeout(ctx, DefaultPostCommitRefreshTimeout)
		recovered := r.recoverAvailableBindings(probeCtx, snap.bindingGeneration, roots)
		cancel()
		if recovered || r.Snapshot().bindingGeneration != snap.bindingGeneration {
			delay = initial
		} else {
			delay = min(2*delay, 30*time.Second)
		}
	}
}

// Probe outside the refresh lock so even a hung checkout cannot delay an
// attachment or a worker shutdown. Re-read the catalog bindings under the
// publication lock. Never re-run startup reconciliation or replace healthy slots.
func (r *ACPRuntime) recoverAvailableBindings(ctx context.Context, generation uint64, roots map[string]string) bool {
	if r.checkRuntimeAdmission() != nil {
		return false
	}
	paths := make([]string, 0, len(roots))
	for _, root := range roots {
		paths = append(paths, root)
	}
	probes, err := inspectBindingRepositories(ctx, paths)
	if err != nil {
		return false
	}
	for id, path := range roots {
		if probe := probes[path]; probe.err != nil || probe.repo.CommonDir == "" {
			delete(roots, id)
		}
	}
	if len(roots) == 0 {
		return false
	}
	release, err := r.acquireRefresh(ctx)
	if err != nil {
		return false
	}
	defer release()
	prev := r.Snapshot()
	if prev.bindingGeneration != generation || r.checkRuntimeAdmission() != nil {
		return false
	}
	next := *prev
	next.Resolved.Config.Projects = maps.Clone(prev.Resolved.Config.Projects)
	next.Resolved.BoundProjects = maps.Clone(prev.Resolved.BoundProjects)
	next.Resolved.CatalogReviews = maps.Clone(prev.Resolved.CatalogReviews)
	next.Resolved.CatalogDeliveryChecks = maps.Clone(prev.Resolved.CatalogDeliveryChecks)
	next.Resolved.PendingIdentity = maps.Clone(prev.Resolved.PendingIdentity)
	next.Resolved.BindingIssues = maps.Clone(prev.Resolved.BindingIssues)
	next.ProjectRepoDirs = maps.Clone(prev.ProjectRepoDirs)
	next.WorkspaceRepoDirs = maps.Clone(prev.WorkspaceRepoDirs)
	if !r.restoreVerifiedBindings(ctx, &next, roots, probes) || ctx.Err() != nil || r.checkRuntimeAdmission() != nil {
		return false
	}
	r.publish(buildACPRuntimeSnapshot(prev.Generation+1, true, r.paths, r.instance, r.baseConfig, next.Resolved,
		next.ProjectRoots, next.ProjectRepoDirs, next.WorkspaceRepoDirs, r.extraForbiddenRoots))
	return true
}

func (r *ACPRuntime) restoreVerifiedBindings(ctx context.Context, next *ACPRuntimeSnapshot, roots map[string]string, probes map[string]repoInspectOutcome) bool {
	projects, bindings, err := r.db.ListProjectsWithACPBindings(ctx)
	if err != nil {
		return false
	}
	byID := make(map[string]domain.Project, len(projects))
	for _, p := range projects {
		byID[p.ID] = p
	}
	fresh := acp.ResolveBindings(r.baseConfig, byID, bindings)
	restored := false
	for id, path := range roots {
		binding, ok := fresh.BoundProjects[id]
		if !ok || binding.CanonicalRoot != path {
			continue
		}
		repo := probes[path].repo
		if binding.RepoCommonDir != repo.CommonDir || (binding.ObjectFormat != "" && binding.ObjectFormat != repo.ObjectFormat) {
			continue
		}
		proj, issues := acp.ValidateCandidateBinding(r.baseConfig, next.Resolved.Config.Projects, binding)
		if len(issues) != 0 {
			continue
		}
		next.Resolved.Config.Projects[id] = proj
		next.Resolved.BoundProjects[id] = binding
		delete(next.Resolved.BindingIssues, id)
		delete(next.Resolved.PendingIdentity, id)
		next.ProjectRepoDirs[id] = repo.CommonDir
		next.WorkspaceRepoDirs[path] = repo.CommonDir
		restored = true
	}
	return restored
}
