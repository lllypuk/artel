package domain

// WorktreeCleanupItem reports the read-only safety classification or cleanup
// outcome of one request worktree for a specific local target branch.
type WorktreeCleanupItem struct {
	RequestID      string   `json:"request_id"`
	RequestState   string   `json:"request_state"`
	Branch         string   `json:"branch"`
	WorktreePath   string   `json:"worktree_path"`
	WorkspaceState string   `json:"workspace_state"`
	BaseRevision   string   `json:"base_revision,omitempty"`
	HeadRevision   string   `json:"head_revision,omitempty"`
	ResultRevision string   `json:"result_revision,omitempty"`
	Merged         bool     `json:"merged"`
	Clean          bool     `json:"clean"`
	Eligible       bool     `json:"eligible"`
	Cleaned        bool     `json:"cleaned,omitempty"`
	BranchKept     bool     `json:"branch_kept,omitempty"`
	SkipReasons    []string `json:"skip_reasons,omitempty"`
}

// WorktreeCleanupPreview is the read-only dry-run report of clean unused
// worktrees proven merged into an explicit local target branch.
type WorktreeCleanupPreview struct {
	ProjectID      string                `json:"project_id"`
	TargetBranch   string                `json:"target_branch"`
	TargetRevision string                `json:"target_revision"`
	BranchPolicy   string                `json:"branch_policy"`
	PreviewDigest  string                `json:"preview_digest"`
	Eligible       []WorktreeCleanupItem `json:"eligible"`
	Skipped        []WorktreeCleanupItem `json:"skipped"`
	EligibleCount  int                   `json:"eligible_count"`
	SkippedCount   int                   `json:"skipped_count"`
	GeneratedAt    string                `json:"generated_at"`
}

// WorktreeCleanupExecuteInput explicitly confirms removal of the exact
// worktrees captured in a prior preview without touching local branches.
type WorktreeCleanupExecuteInput struct {
	TargetBranch  string   `json:"target_branch"`
	PreviewDigest string   `json:"preview_digest"`
	Confirm       bool     `json:"confirm"`
	RequestIDs    []string `json:"request_ids,omitempty"`
}

// WorktreeCleanupResult summarizes the confirmed cleanup execution.
type WorktreeCleanupResult struct {
	ProjectID      string                `json:"project_id"`
	TargetBranch   string                `json:"target_branch"`
	TargetRevision string                `json:"target_revision"`
	BranchPolicy   string                `json:"branch_policy"`
	PreviewDigest  string                `json:"preview_digest"`
	Cleaned        []WorktreeCleanupItem `json:"cleaned"`
	Skipped        []WorktreeCleanupItem `json:"skipped"`
	CleanedCount   int                   `json:"cleaned_count"`
	SkippedCount   int                   `json:"skipped_count"`
	CompletedAt    string                `json:"completed_at"`
}
