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

type cleanupIntentItem struct {
	RequestID      string                     `json:"request_id"`
	ResultRevision string                     `json:"result_revision"`
	Item           domain.WorktreeCleanupItem `json:"item"`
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
	preview, _, _, err := w.buildCleanupPreviewLocked(ctx, projectID, projectRoot, targetBranch, cands)
	return preview, err
}

// ExecuteWorktreeCleanup removes ONLY clean, unused, locally-merged worktree
// directories matching a confirmed preview_digest while preserving local
// branches (artel/request/<id>). Every safety invariant is re-verified under
// the per-project lock and verify-only Git ref locks before deleting each
// worktree, and unfinished intents survive daemon restarts without false
// stale-preview errors on idempotent retry.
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

	if replay, found, err := w.store.LookupWorktreeCleanupReceipt(ctx, projectID, key, payloadHash); err != nil {
		return store.Result{}, err
	} else if found {
		return replay, nil
	}
	if intent, found, err := w.store.LookupWorktreeCleanupIntent(ctx, projectID, key, payloadHash); err != nil {
		return store.Result{}, err
	} else if found {
		return w.resumeCleanupIntentLocked(ctx, projectID, key, payloadHash, projectRoot, intent)
	}

	cands, projectRoot, err := w.store.ListProjectWorkspacesForCleanup(ctx, projectID, in.RequestIDs)
	if err != nil {
		return store.Result{}, err
	}
	livePreview, evaluated, targetRepoCommonDir, err := w.buildCleanupPreviewLocked(ctx, projectID, projectRoot, in.TargetBranch, cands)
	if err != nil {
		return store.Result{}, err
	}
	if livePreview.PreviewDigest != in.PreviewDigest {
		return store.Result{}, domain.Conflict("worktree cleanup preview is stale; re-run preview before confirming")
	}

	intentItems := make([]cleanupIntentItem, 0, len(evaluated))
	for _, ev := range evaluated {
		intentItems = append(intentItems, cleanupIntentItem{
			RequestID:      ev.cand.RequestID,
			ResultRevision: ev.cand.ResultRevision,
			Item:           ev.item,
		})
	}
	itemsJSON, err := json.Marshal(intentItems)
	if err != nil {
		return store.Result{}, err
	}
	if err := w.store.SaveWorktreeCleanupIntent(ctx, store.WorktreeCleanupIntent{
		ProjectID:      projectID,
		Key:            key,
		PayloadHash:    payloadHash,
		TargetBranch:   in.TargetBranch,
		TargetRevision: livePreview.TargetRevision,
		PreviewDigest:  livePreview.PreviewDigest,
		ItemsJSON:      string(itemsJSON),
	}); err != nil {
		return store.Result{}, err
	}

	cleaned, skipped, applyErr := w.applyCleanupCandidatesLocked(ctx, projectID, key, projectRoot, targetRepoCommonDir, in.TargetBranch, livePreview, evaluated)
	if applyErr != nil {
		// Preserve durable worktree_cleanup_intents for same-key retry & startup recovery.
		return store.Result{}, applyErr
	}
	return w.finalizeCleanupReceipt(ctx, projectID, key, payloadHash, in.TargetBranch, livePreview.TargetRevision, livePreview.PreviewDigest, cleaned, skipped)
}

// RecoverInterruptedWorktreeCleanups reconciles any request_workspaces left in
// 'cleaning' state after a daemon crash: intact checkouts roll back to 'ready',
// while already-removed (or '.deleting') checkouts finish to 'cleaned' using
// the exact cleanup intent bound by ws.CleanupKey.
func (w *RequestWorkspaces) RecoverInterruptedWorktreeCleanups(ctx context.Context) error {
	cleaning, err := w.store.ListCleaningWorkspaces(ctx)
	if err != nil {
		return err
	}
	if len(cleaning) == 0 {
		return nil
	}
	m := w.currentManager()
	for _, cw := range cleaning {
		ws := cw.Workspace
		unlock, lErr := w.lockPath(ctx, ws.ProjectRoot)
		if lErr != nil {
			continue
		}
		intact, gone := m.ReconcileInterruptedCleanup(ctx, ws)
		switch {
		case intact:
			_ = w.store.RollbackWorktreeCleanup(ctx, ws.RequestID, ws.CleanupKey)
		case gone:
			if intent, ok, iErr := w.store.LookupWorktreeCleanupIntentByKey(ctx, cw.ProjectID, ws.CleanupKey); iErr == nil && ok {
				_, _ = w.store.FinishWorktreeCleanup(ctx, ws.RequestID, ws.CleanupKey, intent.TargetBranch, intent.TargetRevision)
			}
		}
		unlock()
	}
	return nil
}

func (w *RequestWorkspaces) resumeCleanupIntentLocked(
	ctx context.Context,
	projectID, key, payloadHash, projectRoot string,
	intent store.WorktreeCleanupIntent,
) (store.Result, error) {
	var intentItems []cleanupIntentItem
	if err := json.Unmarshal([]byte(intent.ItemsJSON), &intentItems); err != nil {
		return store.Result{}, err
	}
	m := w.currentManager()
	_, targetRepoCommonDir, _ := m.ResolveLocalTargetBranchHead(ctx, projectRoot, "", intent.TargetBranch)

	cleaned := []domain.WorktreeCleanupItem{}
	skipped := []domain.WorktreeCleanupItem{}
	for _, ii := range intentItems {
		if !ii.Item.Eligible {
			skipped = append(skipped, ii.Item)
			continue
		}
		ws, found, err := w.store.RequestWorkspace(ctx, ii.RequestID)
		if err != nil {
			return store.Result{}, err
		}
		if !found {
			item := ii.Item
			item.Eligible = false
			item.SkipReasons = append(item.SkipReasons, "workspace_missing")
			skipped = append(skipped, item)
			continue
		}
		item, ok, fatalErr := w.resumeOneIntentWorkspace(ctx, m, projectID, key, projectRoot, targetRepoCommonDir, intent, ii, ws)
		if fatalErr != nil {
			// Do not retire the intent or save a misleading 200 receipt when
			// finalization persistence fails; allow idempotent retry to finish.
			return store.Result{}, fatalErr
		}
		if ok {
			cleaned = append(cleaned, item)
		} else {
			skipped = append(skipped, item)
		}
	}
	return w.finalizeCleanupReceipt(ctx, projectID, key, payloadHash, intent.TargetBranch, intent.TargetRevision, intent.PreviewDigest, cleaned, skipped)
}

func (w *RequestWorkspaces) resumeOneIntentWorkspace(
	ctx context.Context,
	m worktree.Manager,
	projectID, key, projectRoot, targetRepoCommonDir string,
	intent store.WorktreeCleanupIntent,
	ii cleanupIntentItem,
	ws store.RequestWorkspace,
) (domain.WorktreeCleanupItem, bool, error) {
	switch ws.State {
	case store.RequestWorkspaceCleaned:
		item := ii.Item
		item.WorkspaceState = ws.State
		if ws.CleanupKey == key && ws.CleanedTargetBranch == intent.TargetBranch && ws.CleanedTargetRevision == intent.TargetRevision {
			item.Cleaned = true
			item.BranchKept = true
			return item, true, nil
		}
		item.Eligible = false
		item.SkipReasons = append(item.SkipReasons, "already_cleaned_by_other_operation")
		return item, false, nil
	case store.RequestWorkspaceCleaning:
		if ws.CleanupKey != key {
			item := ii.Item
			item.WorkspaceState = ws.State
			item.Eligible = false
			item.SkipReasons = append(item.SkipReasons, "workspace_cleaning")
			return item, false, nil
		}
		return w.reconcileCleaningIntentItem(ctx, m, ws, key, intent, ii)
	case store.RequestWorkspaceReady:
		ev := evaluatedCleanupCandidate{
			cand: store.CleanupWorkspaceCandidate{
				RequestID:      ii.RequestID,
				ProjectID:      projectID,
				ResultRevision: ii.ResultRevision,
				Workspace:      ws,
			},
			item: ii.Item,
		}
		return w.removeOneVerifiedCleanupCandidate(ctx, m, projectID, key, projectRoot, targetRepoCommonDir, intent.TargetBranch, intent.TargetRevision, ev)
	default:
		item := ii.Item
		item.WorkspaceState = ws.State
		item.Eligible = false
		item.SkipReasons = append(item.SkipReasons, "workspace_not_ready")
		return item, false, nil
	}
}

func (w *RequestWorkspaces) reconcileCleaningIntentItem(
	ctx context.Context,
	m worktree.Manager,
	ws store.RequestWorkspace,
	key string,
	intent store.WorktreeCleanupIntent,
	ii cleanupIntentItem,
) (domain.WorktreeCleanupItem, bool, error) {
	intact, gone := m.ReconcileInterruptedCleanup(ctx, ws)
	persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer persistCancel()
	if gone {
		updatedWS, err := w.store.FinishWorktreeCleanup(persistCtx, ws.RequestID, key, intent.TargetBranch, intent.TargetRevision)
		if err != nil {
			return domain.WorktreeCleanupItem{}, false, err
		}
		item := ii.Item
		item.WorkspaceState = updatedWS.State
		item.Cleaned = true
		item.BranchKept = true
		return item, true, nil
	}
	if intact {
		if rbErr := w.store.RollbackWorktreeCleanup(persistCtx, ws.RequestID, key); rbErr != nil {
			return domain.WorktreeCleanupItem{}, false, rbErr
		}
		item := ii.Item
		item.Eligible = false
		item.WorkspaceState = store.RequestWorkspaceReady
		item.SkipReasons = append(item.SkipReasons, "cleanup_interrupted")
		return item, false, nil
	}
	// Workspace remains unresolved in 'cleaning' state: fail loudly without
	// saving a 200 receipt so the durable intent survives for retry/startup recovery.
	return domain.WorktreeCleanupItem{}, false, domain.Conflict("worktree cleanup interrupted and unresolved; retry after filesystem recovery")
}

func (w *RequestWorkspaces) finalizeCleanupReceipt(
	ctx context.Context,
	projectID, key, payloadHash, targetBranch, targetRev, previewDigest string,
	cleaned, skipped []domain.WorktreeCleanupItem,
) (store.Result, error) {
	out := domain.WorktreeCleanupResult{
		ProjectID:      projectID,
		TargetBranch:   targetBranch,
		TargetRevision: targetRev,
		BranchPolicy:   worktreeCleanupBranchPolicyKeep,
		PreviewDigest:  previewDigest,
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
	projectID, key, projectRoot, targetRepoCommonDir, targetBranch string,
	livePreview domain.WorktreeCleanupPreview,
	evaluated []evaluatedCleanupCandidate,
) (cleaned, skipped []domain.WorktreeCleanupItem, err error) {
	cleaned = []domain.WorktreeCleanupItem{}
	skipped = append([]domain.WorktreeCleanupItem{}, livePreview.Skipped...)
	m := w.currentManager()

	for _, ev := range evaluated {
		if !ev.item.Eligible {
			continue
		}
		item, ok, fatalErr := w.removeOneVerifiedCleanupCandidate(ctx, m, projectID, key, projectRoot, targetRepoCommonDir, targetBranch, livePreview.TargetRevision, ev)
		if fatalErr != nil {
			return nil, nil, fatalErr
		}
		if ok {
			cleaned = append(cleaned, item)
		} else {
			skipped = append(skipped, item)
		}
	}
	return cleaned, skipped, nil
}

func (w *RequestWorkspaces) removeOneVerifiedCleanupCandidate(
	ctx context.Context,
	m worktree.Manager,
	projectID, key, projectRoot, targetRepoCommonDir, targetBranch, expectedTargetRev string,
	ev evaluatedCleanupCandidate,
) (domain.WorktreeCleanupItem, bool, error) {
	ws := ev.cand.Workspace
	skipWith := func(state, reason string) (domain.WorktreeCleanupItem, bool, error) {
		item := ev.item
		item.WorkspaceState = state
		item.Eligible = false
		item.SkipReasons = append(item.SkipReasons, reason)
		return item, false, nil
	}
	if targetRepoCommonDir != "" && ws.RepoCommonDir != targetRepoCommonDir {
		return skipWith(ws.State, "repository_mismatch")
	}
	curTargetRev, curRepoDir, tErr := m.ResolveLocalTargetBranchHead(ctx, projectRoot, targetRepoCommonDir, targetBranch)
	if tErr != nil || curTargetRev != expectedTargetRev || (targetRepoCommonDir != "" && curRepoDir != targetRepoCommonDir) {
		return skipWith(ws.State, "target_branch_changed_before_remove")
	}
	recheck := m.InspectWorktreeForCleanup(ctx, ws, ev.cand.ResultRevision, targetBranch, expectedTargetRev)
	if !recheck.Eligible || recheck.HeadRevision != ev.item.HeadRevision {
		if len(recheck.Reasons) > 0 {
			return skipWith(ws.State, recheck.Reasons[0])
		}
		return skipWith(ws.State, "worktree_changed_before_remove")
	}

	beginCtx, beginCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	beginErr := w.store.BeginWorktreeCleanup(beginCtx, projectID, ws.RequestID, key, ws)
	beginCancel()
	if beginErr != nil {
		return skipWith(ws.State, "state_changed_before_remove")
	}

	rmErr := m.RemoveCleanedWorktreeFenced(ctx, ws, targetBranch, expectedTargetRev, ev.item.HeadRevision)
	// Start a fresh bounded persistence context AFTER Git removal returns so a
	// slow Git operation cannot expire the final SQLite state update.
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer finishCancel()
	if rmErr != nil {
		intact, gone := m.ReconcileInterruptedCleanup(finishCtx, ws)
		if gone {
			updatedWS, finErr := w.store.FinishWorktreeCleanup(finishCtx, ws.RequestID, key, targetBranch, expectedTargetRev)
			if finErr != nil {
				return domain.WorktreeCleanupItem{}, false, finErr
			}
			item := ev.item
			item.WorkspaceState = updatedWS.State
			item.Cleaned = true
			item.BranchKept = true
			return item, true, nil
		}
		if intact {
			if rbErr := w.store.RollbackWorktreeCleanup(finishCtx, ws.RequestID, key); rbErr != nil {
				return domain.WorktreeCleanupItem{}, false, rbErr
			}
			return skipWith(store.RequestWorkspaceReady, "worktree_remove_failed")
		}
		// Workspace remains in 'cleaning' (e.g., partial .deleting failure):
		// fail loudly and preserve durable intent instead of retiring it with HTTP 200.
		return domain.WorktreeCleanupItem{}, false, MapWorkspaceAPIError(rmErr)
	}
	updatedWS, finErr := w.store.FinishWorktreeCleanup(finishCtx, ws.RequestID, key, targetBranch, expectedTargetRev)
	if finErr != nil {
		// Fail loudly without saving a 200 receipt so durable intent survives for retry/startup recovery.
		return domain.WorktreeCleanupItem{}, false, finErr
	}
	item := ev.item
	item.WorkspaceState = updatedWS.State
	item.Cleaned = true
	item.BranchKept = true
	return item, true, nil
}

func (w *RequestWorkspaces) buildCleanupPreviewLocked(
	ctx context.Context,
	projectID, projectRoot, targetBranch string,
	cands []store.CleanupWorkspaceCandidate,
) (domain.WorktreeCleanupPreview, []evaluatedCleanupCandidate, string, error) {
	m := w.currentManager()
	targetRev, targetRepoCommonDir, err := m.ResolveLocalTargetBranchHead(ctx, projectRoot, "", targetBranch)
	if err != nil {
		return domain.WorktreeCleanupPreview{}, nil, "", MapWorkspaceAPIError(err)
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
		if ws.RepoCommonDir != targetRepoCommonDir {
			reasons = append(reasons, "repository_mismatch")
		}
		// Never run live Git probes on workspaces already excluded by store
		// blockers or repository identity mismatch.
		if ws.State == store.RequestWorkspaceReady && len(reasons) == 0 {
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
	return preview, evaluated, targetRepoCommonDir, nil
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
