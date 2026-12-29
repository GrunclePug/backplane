-- The last check couldn't ask tend, so nobody knows whether it was busy. That used to be
-- tend_lock_held = 2.
ALTER TABLE managed_host_snapshots ADD COLUMN tend_unknown INTEGER NOT NULL DEFAULT 0;
UPDATE managed_host_snapshots SET tend_unknown = 1, tend_lock_held = 0 WHERE tend_lock_held = 2;

-- Replaced by tend_services_pending, and not written since.
ALTER TABLE managed_host_snapshots DROP COLUMN tend_t3_restart_pending;
