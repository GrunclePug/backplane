-- Notifications are queued with the incident that causes them and removed once
-- delivered, so an unreachable webhook or a restart can't lose one.
CREATE TABLE alert_deliveries (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    webhook_id      INTEGER NOT NULL REFERENCES alert_webhooks(id) ON DELETE CASCADE,
    severity        TEXT NOT NULL,
    title           TEXT NOT NULL,
    message         TEXT NOT NULL DEFAULT '',
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at DATETIME NOT NULL,
    created_at      DATETIME NOT NULL
);
CREATE INDEX idx_alert_deliveries_webhook ON alert_deliveries(webhook_id, id);

ALTER TABLE alert_webhooks ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
