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
 UNIQUE(repo_common_dir, branch),
 UNIQUE(worktree_path),
 CHECK((state = 'binding' AND ready_at IS NULL) OR (state = 'ready' AND ready_at IS NOT NULL))
);
PRAGMA user_version=12;
