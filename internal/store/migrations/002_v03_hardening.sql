-- v0.3.0 hardening, CRUD, monitoring flap-damping, and IPAM conflict tracking.

ALTER TABLE integrations ADD COLUMN local_username TEXT NOT NULL DEFAULT '';
ALTER TABLE integrations ADD COLUMN local_password TEXT NOT NULL DEFAULT '';

ALTER TABLE probes ADD COLUMN insecure_tls INTEGER NOT NULL DEFAULT 0;
ALTER TABLE probes ADD COLUMN fail_threshold INTEGER NOT NULL DEFAULT 2;
ALTER TABLE probes ADD COLUMN consecutive_failures INTEGER NOT NULL DEFAULT 0;

ALTER TABLE alert_events ADD COLUMN source_key TEXT NOT NULL DEFAULT '';
ALTER TABLE alert_events ADD COLUMN resolved_at DATETIME;
CREATE INDEX idx_alert_events_source_open ON alert_events(source_key, resolved_at);

ALTER TABLE ip_allocations ADD COLUMN conflict_mac TEXT NOT NULL DEFAULT '';
ALTER TABLE ip_allocations ADD COLUMN conflict_hostname TEXT NOT NULL DEFAULT '';
