ALTER TABLE device_ports ADD COLUMN face TEXT NOT NULL DEFAULT 'front';
ALTER TABLE cables ADD COLUMN port_a_side TEXT NOT NULL DEFAULT 'front';
ALTER TABLE cables ADD COLUMN port_b_side TEXT NOT NULL DEFAULT 'front';

-- Patch panels provide passthrough keystone jacks accessible from both front and rear elevations.
UPDATE device_ports
SET face = 'both'
WHERE device_id IN (SELECT id FROM devices WHERE category = 'patch_panel');

-- Keep existing rear-mounted device ports facing the rear elevation.
UPDATE device_ports
SET face = 'rear'
WHERE device_id IN (SELECT id FROM devices WHERE face = 'rear')
  AND face = 'front';

-- Sync cable endpoint sides for any ports migrated to rear.
UPDATE cables
SET port_a_side = 'rear'
WHERE port_a_id IN (SELECT id FROM device_ports WHERE face = 'rear');

UPDATE cables
SET port_b_side = 'rear'
WHERE port_b_id IN (SELECT id FROM device_ports WHERE face = 'rear');
