-- v0.7.0: rack monitors, shelves, and nested hosted/attached devices
-- (e.g., Raspberry Pi mounted on a rack monitor, modem sitting on a rack shelf).

ALTER TABLE devices ADD COLUMN parent_device_id INTEGER REFERENCES devices(id) ON DELETE CASCADE;
ALTER TABLE devices ADD COLUMN slot_order INTEGER NOT NULL DEFAULT 0;
CREATE INDEX idx_devices_parent ON devices(parent_device_id);
