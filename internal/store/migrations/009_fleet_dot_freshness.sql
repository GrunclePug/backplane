ALTER TABLE managed_host_snapshots ADD COLUMN dot_branch TEXT NOT NULL DEFAULT '';
ALTER TABLE managed_host_snapshots ADD COLUMN dot_upstream_commit TEXT NOT NULL DEFAULT '';
ALTER TABLE managed_host_snapshots ADD COLUMN dot_behind INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN dot_ahead INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN dot_fetched_at DATETIME;
ALTER TABLE managed_host_snapshots ADD COLUMN dot_fetch_error TEXT NOT NULL DEFAULT '';
