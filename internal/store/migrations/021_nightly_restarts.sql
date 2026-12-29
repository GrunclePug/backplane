-- Whether a host may restart at night when an update needs it.
ALTER TABLE managed_hosts ADD COLUMN auto_restart INTEGER NOT NULL DEFAULT 0;

-- What went wrong with its last restart, until it is over. No host is restarted while one has a problem.
ALTER TABLE managed_hosts ADD COLUMN restart_problem TEXT NOT NULL DEFAULT '';

-- Since when tend has said that a restart is due.
ALTER TABLE managed_host_snapshots ADD COLUMN restart_due_since TIMESTAMP;

-- Where a notification leads to: the address Backplane was opened with when the webhook was added or tested.
ALTER TABLE alert_webhooks ADD COLUMN home_url TEXT NOT NULL DEFAULT '';

-- The newest night whose decisions a webhook has been told.
ALTER TABLE alert_webhooks ADD COLUMN told_at TIMESTAMP;
UPDATE alert_webhooks SET told_at = CURRENT_TIMESTAMP;

-- The decisions a webhook's daily messages have told, and the notification that did. source is the
-- machine or the integration they come from.
CREATE TABLE told_decisions (
    webhook_id  INTEGER NOT NULL REFERENCES alert_webhooks(id) ON DELETE CASCADE,
    key         TEXT NOT NULL,
    source      TEXT NOT NULL,
    delivery_id INTEGER NOT NULL,
    seen_at     TIMESTAMP NOT NULL,
    PRIMARY KEY (webhook_id, key)
);
