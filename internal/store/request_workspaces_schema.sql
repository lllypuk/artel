CREATE TABLE IF NOT EXISTS request_workspaces (
 request_id TEXT PRIMARY KEY NOT NULL REFERENCES work_requests(id),
 project_root TEXT NOT NULL,
 repo_common_dir TEXT NOT NULL,
 base_revision TEXT NOT NULL,
 branch TEXT NOT NULL,
 worktree_path TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('binding','ready')),
 created_at TEXT NOT NULL,
 ready_at TEXT,
 worktree_dev TEXT,
 worktree_ino TEXT,
 git_file_dev TEXT,
 git_file_ino TEXT,
 admin_git_dir TEXT,
 admin_marker TEXT,
 UNIQUE(repo_common_dir, branch),
 UNIQUE(worktree_path),
 UNIQUE(admin_marker),
 CHECK(
  (state = 'binding' AND ready_at IS NULL AND worktree_dev IS NULL AND worktree_ino IS NULL AND git_file_dev IS NULL AND git_file_ino IS NULL AND admin_git_dir IS NULL AND admin_marker IS NULL)
  OR
  (state = 'ready' AND ready_at IS NOT NULL AND worktree_dev IS NOT NULL AND worktree_ino IS NOT NULL AND git_file_dev IS NOT NULL AND git_file_ino IS NOT NULL AND admin_git_dir IS NOT NULL AND admin_marker IS NOT NULL)
 )
);
PRAGMA user_version=12;
