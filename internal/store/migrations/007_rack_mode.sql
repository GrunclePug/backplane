-- Add rack mode ('live' | 'blueprint') so planning/design racks stay isolated from live telemetry,
-- background hardware reconciliation, LLDP cable suggestions, and live control actions.
ALTER TABLE racks ADD COLUMN mode TEXT NOT NULL DEFAULT 'live' CHECK (mode IN ('live', 'blueprint'));
