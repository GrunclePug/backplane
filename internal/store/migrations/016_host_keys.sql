-- The only host key accepted from a machine. Empty means that known_hosts decides, until a check
-- has saved the key that worked.
ALTER TABLE managed_hosts ADD COLUMN host_key TEXT NOT NULL DEFAULT '';
