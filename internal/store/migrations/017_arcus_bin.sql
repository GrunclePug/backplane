-- Where arcus was found last. Until now, it was only ever started from /usr/local/bin.
ALTER TABLE managed_host_snapshots ADD COLUMN arcus_bin TEXT NOT NULL DEFAULT '';
UPDATE managed_host_snapshots SET arcus_bin = '/usr/local/bin/arcus' WHERE arcus_version <> '';
