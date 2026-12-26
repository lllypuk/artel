package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/store"
	"github.com/lllypuk/artel/internal/worktree"
)

const worktreeCleanupBranchPolicyKeep = "keep_local_branch"

type evaluatedCleanupCandidate struct {
	cand store.CleanupWorkspaceCandidate
	item domain.WorktreeCleanupItem
}

// PreviewWorktreeCleanup performs a read-only inspection of projectID's
// request worktrees against an explicit local target branch (refs/heads/<target>).
// It never mutates Git, disk, or SQLite and returns a deterministic
// preview_digest binding the exact eligible set and target revision.
func (w *RequestWorkspaces) PreviewWorktreeCleanup(
	ctx context.Context,
	projectID, targetBranch string,
	requestIDs []string,
) (domain.WorktreeCleanupPreview, error) {
	if !domain.ValidDeliveryBranchName(targetBranch) {
		return domain.WorktreeCleanupPreview{}, domain.Invalid("canonical local target_branch required")
	}
	cands, projectRoot, err := w.store.ListProjectWorkspacesForCleanup(ctx, projectID, requestIDs)
	if err != nil {
		return domain.WorktreeCleanupPreview{}, err
	}
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return domain.WorktreeCleanupPreview{}, MapWorkspaceAPIError(err)
	}
	defer unlock()
	preview, _, err := w.buildCleanupPreviewLocked(ctx, projectID, projectRoot, targetBranch, cands)
	return preview, err
}

// ExecuteWorktreeCleanup removes ONLY clean, unused, locally-merged worktree
// directories matching a confirmed preview_digest while preserving local
// branches (artel/request/<id>). Every safety invariant is re-verified under
// the per-project lock before deleting each worktree.
func (w *RequestWorkspaces) ExecuteWorktreeCleanup(
	ctx context.Context,
	projectID, key string,
	in domain.WorktreeCleanupExecuteInput,
) (store.Result, error) {
	if !in.Confirm {
		return store.Result{}, domain.Invalid("explicit confirm=true required for worktree cleanup")
	}
	if !domain.ValidDeliveryBranchName(in.TargetBranch) {
		return store.Result{}, domain.Invalid("canonical local target_branch required")
	}
	if strings.TrimSpace(in.PreviewDigest) == "" {
		return store.Result{}, domain.Invalid("preview_digest from cleanup-preview is required")
	}
	payloadHash, err := hashCleanupExecuteInput(projectID, in)
	if err != nil {
		return store.Result{}, err
	}
	if replay, found, err := w.store.LookupWorktreeCleanupReceipt(ctx, projectID, key, payloadHash); err != nil {
		return store.Result{}, err
	} else if found {
		return replay, nil
	}

	_, projectRoot, err := w.store.ListProjectWorkspacesForCleanup(ctx, projectID, in.RequestIDs)
	if err != nil {
		return store.Result{}, err
	}
	unlock, err := w.lockPath(ctx, projectRoot)
	if err != nil {
		return store.Result{}, MapWorkspaceAPIError(err)
	}
	defer unlock()

	// Re-check receipt under lock in case a concurrent duplicate finished first.
	if replay, found, err := w.store.LookupWorktreeCleanupReceipt(ctx, projectID, key, payloadHash); err != nil {
		return store.Result{}, err
	} else if found {
		return replay, nil
	}

	// Reload store state under lock for full TOCTOU re-verification.
	cands, projectRoot, err := w.store.ListProjectWorkspacesForCleanup(ctx, projectID, in.RequestIDs)
	if err != nil {
		return store.Result{}, err
	}
	livePreview, evaluated, err := w.buildCleanupPreviewLocked(ctx, projectID, projectRoot, in.TargetBranch, cands)
	if err != nil {
		return store.Result{}, err
	}
	if livePreview.PreviewDigest != in.PreviewDigest {
		return store.Result{}, domain.Conflict("worktree cleanup preview is stale; re-run preview before confirming")
	}

	cleaned, skipped := w.applyCleanupCandidatesLocked(ctx, projectID, projectRoot, in.TargetBranch, livePreview, evaluated)
	out := domain.WorktreeCleanupResult{
		ProjectID:      projectID,
		TargetBranch:   in.TargetBranch,
		TargetRevision: livePreview.TargetRevision,
		BranchPolicy:   worktreeCleanupBranchPolicyKeep,
		PreviewDigest:  livePreview.PreviewDigest,
		Cleaned:        cleaned,
		Skipped:        skipped,
		CleanedCount:   len(cleaned),
		SkippedCount:   len(skipped),
		CompletedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}
	body, err := json.Marshal(out)
	if err != nil {
		return store.Result{}, err
	}
	res := store.Result{Status: 200, Body: body}
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer persistCancel()
	if err := w.store.SaveWorktreeCleanupReceipt(persistCtx, projectID, key, payloadHash, res); err != nil {
		return store.Result{}, err
	}
	return res, nil
}

func (w *RequestWorkspaces) applyCleanupCandidatesLocked(
	ctx context.Context,
	projectID, projectRoot, targetBranch string,
	livePreview domain.WorktreeCleanupPreview,
	evaluated []evaluatedCleanupCandidate,
) (cleaned, skipped []domain.WorktreeCleanupItem) {
	cleaned = []domain.WorktreeCleanupItem{}
	skipped = append([]domain.WorktreeCleanupItem{}, livePreview.Skipped...)
	m := w.currentManager()

	for _, ev := range evaluated {
		if !ev.item.Eligible {
			continue
		}
		item, ok := w.removeOneVerifiedCleanupCandidate(ctx, m, projectID, projectRoot, targetBranch, livePreview.TargetRevision, ev)
		if ok {
			cleaned = append(cleaned, item)
		} else {
			skipped = append(skipped, item)
		}
	}
	return cleaned, skipped
}

func (w *RequestWorkspaces) removeOneVerifiedCleanupCandidate(
	ctx context.Context,
	m worktree.Manager,
	projectID, projectRoot, targetBranch, expectedTargetRev string,
	ev evaluatedCleanupCandidate,
) (domain.WorktreeCleanupItem, bool) {
	ws := ev.cand.Workspace
	skipWith := func(reason string) (domain.WorktreeCleanupItem, bool) {
		item := ev.item
		item.Eligible = false
		item.SkipReasons = append(item.SkipReasons, reason)
		return item, false
	}
	// Re-verify target branch SHA and per-worktree cleanliness (including
	// ignored/untracked files) immediately before removing THIS worktree.
	curTargetRev, _, tErr := m.ResolveLocalTargetBranchHead(ctx, projectRoot, "", targetBranch)
	if tErr != nil || curTargetRev != expectedTargetRev {
		return skipWith("target_branch_changed_before_remove")
	}
	recheck := m.InspectWorktreeForCleanup(ctx, ws, ev.cand.ResultRevision, targetBranch, expectedTargetRev)
	if !recheck.Eligible || recheck.HeadRevision != ev.item.HeadRevision {
		if len(recheck.Reasons) > 0 {
			return skipWith(recheck.Reasons[0])
		}
		return skipWith("worktree_changed_before_remove")
	}

	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer persistCancel()
	if err := w.store.BeginWorktreeCleanup(persistCtx, projectID, ws.RequestID, ws); err != nil {
		return skipWith("state_changed_before_remove")
	}
	if rmErr := m.RemoveCleanedWorktree(ctx, ws); rmErr != nil {
		if worktree.WorktreePathExists(ws.WorktreePath) {
			_ = w.store.RollbackWorktreeCleanup(persistCtx, ws.RequestID)
		}
		return skipWith("worktree_remove_failed")
	}
	updatedWS, finErr := w.store.FinishWorktreeCleanup(persistCtx, ws.RequestID, targetBranch, expectedTargetRev)
	if finErr != nil {
		return skipWith("cleanup_state_persist_failed")
	}
	item := ev.item
	item.WorkspaceState = updatedWS.State
	item.Cleaned = true
	item.BranchKept = true
	return item, true
}

func (w *RequestWorkspaces) buildCleanupPreviewLocked(
	ctx context.Context,
	projectID, projectRoot, targetBranch string,
	cands []store.CleanupWorkspaceCandidate,
) (domain.WorktreeCleanupPreview, []evaluatedCleanupCandidate, error) {
	m := w.currentManager()
	targetRev, _, err := m.ResolveLocalTargetBranchHead(ctx, projectRoot, "", targetBranch)
	if err != nil {
		return domain.WorktreeCleanupPreview{}, nil, MapWorkspaceAPIError(err)
	}

	eligible := []domain.WorktreeCleanupItem{}
	skipped := []domain.WorktreeCleanupItem{}
	evaluated := make([]evaluatedCleanupCandidate, 0, len(cands))

	for _, cand := range cands {
		ws := cand.Workspace
		item := domain.WorktreeCleanupItem{
			RequestID:      cand.RequestID,
			RequestState:   cand.RequestState,
			Branch:         ws.Branch,
			WorktreePath:   ws.WorktreePath,
			WorkspaceState: ws.State,
			BaseRevision:   ws.BaseRevision,
			ResultRevision: cand.ResultRevision,
		}
		reasons := append([]string{}, cand.StoreReasons...)
		if ws.State == store.RequestWorkspaceReady {
			gitInspect := m.InspectWorktreeForCleanup(ctx, ws, cand.ResultRevision, targetBranch, targetRev)
			item.HeadRevision = gitInspect.HeadRevision
			item.Merged = gitInspect.Merged
			item.Clean = gitInspect.Clean
			reasons = append(reasons, gitInspect.Reasons...)
		}
		slices.Sort(reasons)
		reasons = slices.Compact(reasons)
		item.SkipReasons = reasons
		item.Eligible = len(reasons) == 0 && item.Clean && item.Merged
		if item.Eligible {
			eligible = append(eligible, item)
		} else {
			skipped = append(skipped, item)
		}
		evaluated = append(evaluated, evaluatedCleanupCandidate{cand: cand, item: item})
	}

	digest := computeCleanupPreviewDigest(projectID, targetBranch, targetRev, evaluated)
	preview := domain.WorktreeCleanupPreview{
		ProjectID:      projectID,
		TargetBranch:   targetBranch,
		TargetRevision: targetRev,
		BranchPolicy:   worktreeCleanupBranchPolicyKeep,
		PreviewDigest:  digest,
		Eligible:       eligible,
		Skipped:        skipped,
		EligibleCount:  len(eligible),
		SkippedCount:   len(skipped),
		GeneratedAt:    time.Now().UTC().Format(time.RFC3339Nano),
	}
	return preview, evaluated, nil
}

func computeCleanupPreviewDigest(projectID, targetBranch, targetRev string, evaluated []evaluatedCleanupCandidate) string {
	type digestEntry struct {
		RequestID      string `json:"request_id"`
		WorktreePath   string `json:"worktree_path"`
		Branch         string `json:"branch"`
		BaseRevision   string `json:"base_revision"`
		HeadRevision   string `json:"head_revision"`
		ResultRevision string `json:"result_revision"`
		ReadyAt        string `json:"ready_at"`
		AdminMarker    string `json:"admin_marker"`
	}
	entries := make([]digestEntry, 0, len(evaluated))
	for _, ev := range evaluated {
		if !ev.item.Eligible {
			continue
		}
		entries = append(entries, digestEntry{
			RequestID:      ev.cand.RequestID,
			WorktreePath:   ev.cand.Workspace.WorktreePath,
			Branch:         ev.cand.Workspace.Branch,
			BaseRevision:   ev.cand.Workspace.BaseRevision,
			HeadRevision:   ev.item.HeadRevision,
			ResultRevision: ev.cand.ResultRevision,
			ReadyAt:        ev.cand.Workspace.ReadyAt,
			AdminMarker:    ev.cand.Workspace.Identity.AdminMarker,
		})
	}
	slices.SortFunc(entries, func(a, b digestEntry) int {
		return strings.Compare(a.RequestID, b.RequestID)
	})
	raw, _ := json.Marshal(struct {
		ProjectID      string        `json:"project_id"`
		TargetBranch   string        `json:"target_branch"`
		TargetRevision string        `json:"target_revision"`
		BranchPolicy   string        `json:"branch_policy"`
		Eligible       []digestEntry `json:"eligible"`
	}{
		ProjectID:      projectID,
		TargetBranch:   targetBranch,
		TargetRevision: targetRev,
		BranchPolicy:   worktreeCleanupBranchPolicyKeep,
		Eligible:       entries,
	})
	sum := sha256.Sum256(append([]byte("artel.worktree.cleanup.preview.v1\x00"), raw...))
	return hex.EncodeToString(sum[:])
}

func hashCleanupExecuteInput(projectID string, in domain.WorktreeCleanupExecuteInput) (string, error) {
	ids := slices.Clone(in.RequestIDs)
	slices.Sort(ids)
	raw, err := json.Marshal(struct {
		ProjectID     string   `json:"project_id"`
		TargetBranch  string   `json:"target_branch"`
		PreviewDigest string   `json:"preview_digest"`
		Confirm       bool     `json:"confirm"`
		RequestIDs    []string `json:"request_ids,omitempty"`
	}{
		ProjectID:     projectID,
		TargetBranch:  in.TargetBranch,
		PreviewDigest: in.PreviewDigest,
		Confirm:       in.Confirm,
		RequestIDs:    ids,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte("artel.worktree.cleanup.execute.v1\x00"), raw...))
	return hex.EncodeToString(sum[:]), nil
}
