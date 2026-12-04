-- v0.14.0: tend multi-distro update integration and Pending AUR Review cache.

ALTER TABLE managed_hosts ADD COLUMN allow_auto_approve_clean_aur INTEGER NOT NULL DEFAULT 0;

ALTER TABLE managed_host_snapshots ADD COLUMN tend_version TEXT NOT NULL DEFAULT '';
ALTER TABLE managed_host_snapshots ADD COLUMN tend_os_backend TEXT NOT NULL DEFAULT '';
ALTER TABLE managed_host_snapshots ADD COLUMN tend_proxmox INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_sudo_probed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_sudo_ready INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_packages_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_packages_major INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_aur_count INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_aur_flagged INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_reboot_required INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_t3_restart_pending INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_lock_held INTEGER NOT NULL DEFAULT 0;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_json TEXT NOT NULL DEFAULT '{}';

ALTER TABLE fleet_jobs ADD COLUMN run_id TEXT NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS aur_ai_cache (
    pkgbase TEXT NOT NULL,
    commit_sha TEXT NOT NULL,
    command TEXT NOT NULL DEFAULT '',
    advice TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (pkgbase, commit_sha)
);
