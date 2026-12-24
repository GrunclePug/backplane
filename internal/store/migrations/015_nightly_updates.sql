-- When the nightly update was turned on; empty means off. A time rather than a flag, so
-- that a window which had already passed by then isn't reported as missed.
ALTER TABLE managed_hosts ADD COLUMN auto_update_since DATETIME;

-- A scheduled batch has no session behind it. The host's switch authorizes it instead.
ALTER TABLE fleet_batches ADD COLUMN scheduled INTEGER NOT NULL DEFAULT 0;

-- checked_at moves with every attempt. These record the last check that got everything it
-- asked for, since when a host hasn't answered, and since when its tend hasn't.
ALTER TABLE managed_host_snapshots ADD COLUMN complete_at DATETIME;
ALTER TABLE managed_host_snapshots ADD COLUMN tend_silent_since DATETIME;
ALTER TABLE managed_host_snapshots ADD COLUMN unreachable_since DATETIME;
UPDATE managed_host_snapshots SET unreachable_since = checked_at WHERE reachable = 0;

-- Tells a host that is off from one that answers but can't be checked.
ALTER TABLE managed_host_snapshots ADD COLUMN answered INTEGER NOT NULL DEFAULT 1;
UPDATE managed_host_snapshots SET answered = 0 WHERE reachable = 0 AND last_error LIKE 'ssh dial%';
