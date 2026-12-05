CREATE TABLE fleet_batches (
    id            TEXT PRIMARY KEY,
    actor         TEXT NOT NULL,
    authorized_at DATETIME NOT NULL,
    expires_at    DATETIME NOT NULL,
    status        TEXT NOT NULL DEFAULT 'running'
);

CREATE INDEX idx_fleet_batches_status ON fleet_batches(status, authorized_at DESC);

ALTER TABLE managed_host_snapshots ADD COLUMN dot_dirty_files TEXT NOT NULL DEFAULT '';
ALTER TABLE managed_host_snapshots ADD COLUMN dot_incoming_json TEXT NOT NULL DEFAULT '';
ALTER TABLE fleet_jobs ADD COLUMN aur_pushed_sha TEXT NOT NULL DEFAULT '';
