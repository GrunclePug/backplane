CREATE TABLE IF NOT EXISTS device_drives (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    device_id  INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    slot_idx   INTEGER NOT NULL,
    name       TEXT NOT NULL DEFAULT '',
    drive_type TEXT NOT NULL DEFAULT 'hdd', -- nvme, ssd, hdd, disk
    model      TEXT NOT NULL DEFAULT '',
    serial     TEXT NOT NULL DEFAULT '',
    interface  TEXT NOT NULL DEFAULT '',
    size_bytes INTEGER NOT NULL DEFAULT 0,
    rpm        INTEGER NOT NULL DEFAULT 0,
    pool       TEXT NOT NULL DEFAULT '',
    source     TEXT NOT NULL DEFAULT 'auto', -- auto | manual
    UNIQUE(device_id, slot_idx)
);

CREATE INDEX IF NOT EXISTS idx_device_drives_device ON device_drives(device_id);
