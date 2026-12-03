-- Auth hardening: stdlib TOTP 2FA, recovery codes, auth challenges, and elevated-action sessions.
ALTER TABLE users ADD COLUMN totp_secret TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN totp_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN totp_last_step INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN elevated_until DATETIME;

CREATE TABLE user_recovery_codes (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash  TEXT NOT NULL,
    used_at    DATETIME,
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_recovery_codes_user ON user_recovery_codes(user_id);

CREATE TABLE auth_challenges (
    token_hash         TEXT PRIMARY KEY,
    user_id            INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    session_token_hash TEXT REFERENCES sessions(token_hash) ON DELETE CASCADE ON UPDATE CASCADE,
    purpose            TEXT NOT NULL, -- login_2fa | enroll_2fa
    pending_secret     TEXT NOT NULL DEFAULT '',
    attempts           INTEGER NOT NULL DEFAULT 0,
    expires_at         DATETIME NOT NULL,
    remote_addr        TEXT NOT NULL DEFAULT '',
    user_agent         TEXT NOT NULL DEFAULT '',
    created_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX idx_auth_challenges_expires ON auth_challenges(expires_at);

-- Fleet configuration (exported in ConfigBundle; allow_remote_apply always reset to 0 on import).
CREATE TABLE managed_hosts (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    name                TEXT NOT NULL UNIQUE,
    address             TEXT NOT NULL,
    ssh_port            INTEGER NOT NULL DEFAULT 22 CHECK (ssh_port BETWEEN 1 AND 65535),
    ssh_user            TEXT NOT NULL,
    enabled             INTEGER NOT NULL DEFAULT 1,
    allow_remote_apply  INTEGER NOT NULL DEFAULT 0,
    tags                TEXT NOT NULL DEFAULT '',
    notes               TEXT NOT NULL DEFAULT '',
    device_id           INTEGER REFERENCES devices(id) ON DELETE SET NULL,
    config_version      INTEGER NOT NULL DEFAULT 1,
    mutation_seq        INTEGER NOT NULL DEFAULT 0,
    needs_reconcile     INTEGER NOT NULL DEFAULT 0,
    created_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at          DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    UNIQUE (address, ssh_port, ssh_user)
);
CREATE UNIQUE INDEX idx_managed_hosts_device ON managed_hosts(device_id) WHERE device_id IS NOT NULL;

-- Invalidate pending previews whenever device_id changes (including FK ON DELETE SET NULL from
-- DeleteDevice, DeleteDeviceInRack, DeleteRack, or parent-device cascades).
CREATE TRIGGER trg_managed_hosts_device_unlink
AFTER UPDATE OF device_id ON managed_hosts
WHEN OLD.device_id IS NOT NEW.device_id
BEGIN
    UPDATE managed_hosts SET config_version = config_version + 1 WHERE id = NEW.id;
END;

-- Ephemeral host status cache (never exported).
CREATE TABLE managed_host_snapshots (
    host_id              INTEGER PRIMARY KEY REFERENCES managed_hosts(id) ON DELETE CASCADE,
    checked_at           DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    reachable            INTEGER NOT NULL DEFAULT 0,
    busy                 INTEGER NOT NULL DEFAULT 0,
    sudo_probed          INTEGER NOT NULL DEFAULT 0,
    sudo_ready           INTEGER NOT NULL DEFAULT 0,
    arcus_version        TEXT NOT NULL DEFAULT '',
    os_backend           TEXT NOT NULL DEFAULT '',
    state_dir            TEXT NOT NULL DEFAULT '',
    dot_tracked          INTEGER NOT NULL DEFAULT 0,
    dot_repo_root        TEXT NOT NULL DEFAULT '',
    dot_commit           TEXT NOT NULL DEFAULT '',
    dot_dirty            INTEGER NOT NULL DEFAULT 0,
    pending_steps        INTEGER NOT NULL DEFAULT 0,
    pending_plan_hash    TEXT NOT NULL DEFAULT '',
    requires_interactive INTEGER NOT NULL DEFAULT 0,
    doctor_issues        INTEGER NOT NULL DEFAULT 0,
    doctor_repairable    INTEGER NOT NULL DEFAULT 0,
    last_error           TEXT NOT NULL DEFAULT '',
    status_json          TEXT NOT NULL DEFAULT '{}'
);

-- Fleet job & preview history (logs capped at 256 KiB; diffs live here, not in snapshots).
CREATE TABLE fleet_jobs (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id              INTEGER NOT NULL REFERENCES managed_hosts(id) ON DELETE CASCADE,
    batch_id             TEXT NOT NULL DEFAULT '',
    kind                 TEXT NOT NULL, -- status, fetch, merge_plan, preview, apply, on, off, rollback
    actor                TEXT NOT NULL DEFAULT '',
    session_token_hash   TEXT NOT NULL DEFAULT '',
    status               TEXT NOT NULL DEFAULT 'queued', -- queued, running, succeeded, failed, cancelled, outcome_unknown
    action               TEXT NOT NULL DEFAULT '',
    target_ref           TEXT NOT NULL DEFAULT '',
    force_flag           INTEGER NOT NULL DEFAULT 0,
    preview_job_id       INTEGER REFERENCES fleet_jobs(id) ON DELETE SET NULL,
    consumed_at          DATETIME, -- set atomically on preview/merge_plan rows when claimed by an apply
    host_config_version  INTEGER NOT NULL DEFAULT 0,
    host_mutation_seq    INTEGER NOT NULL DEFAULT 0,
    expected_plan_hash   TEXT NOT NULL DEFAULT '',
    result_plan_hash     TEXT NOT NULL DEFAULT '',
    dot_commit_before    TEXT NOT NULL DEFAULT '',
    dot_commit_after     TEXT NOT NULL DEFAULT '',
    plan_json            TEXT NOT NULL DEFAULT '',
    stdout_log           TEXT NOT NULL DEFAULT '',
    stderr_log           TEXT NOT NULL DEFAULT '',
    error_text           TEXT NOT NULL DEFAULT '',
    created_at           DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    started_at           DATETIME,
    finished_at          DATETIME
);
CREATE INDEX idx_fleet_jobs_host_created ON fleet_jobs(host_id, created_at DESC);
CREATE INDEX idx_fleet_jobs_batch ON fleet_jobs(batch_id) WHERE batch_id <> '';
