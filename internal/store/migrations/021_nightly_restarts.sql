-- Whether a host may restart at night when an update needs it.
ALTER TABLE managed_hosts ADD COLUMN auto_restart INTEGER NOT NULL DEFAULT 0;

-- What went wrong with its last restart, until it is over. No host is restarted while one has a problem.
ALTER TABLE managed_hosts ADD COLUMN restart_problem TEXT NOT NULL DEFAULT '';

-- Since when tend has said that a restart is due.
ALTER TABLE managed_host_snapshots ADD COLUMN restart_due_since TIMESTAMP;

-- Where a notification leads to: the address Backplane was opened with when the webhook was added or tested.
ALTER TABLE alert_webhooks ADD COLUMN home_url TEXT NOT NULL DEFAULT '';

-- The decisions the daily message has told. source is the machine or system they come from.
CREATE TABLE told_decisions (
    key     TEXT PRIMARY KEY,
    source  TEXT NOT NULL,
    seen_at TIMESTAMP NOT NULL
);

-- The nights the daily message has been worked out for, by the end of their window.
CREATE TABLE told_nights (ended_at TIMESTAMP PRIMARY KEY);
