-- v0.14.1: tend v2 dual allowlisted binary path and generic service restart tracking.

ALTER TABLE managed_host_snapshots ADD COLUMN tend_bin TEXT NOT NULL DEFAULT '';
ALTER TABLE managed_host_snapshots ADD COLUMN tend_services_pending INTEGER NOT NULL DEFAULT 0;
