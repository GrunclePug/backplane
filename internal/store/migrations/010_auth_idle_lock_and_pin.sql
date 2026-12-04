-- Optional/pausable 2FA, granular 2FA policies, quick-unlock PIN, and server-enforced idle session lock.
ALTER TABLE users ADD COLUMN totp_configured INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN totp_on_login INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN totp_on_unlock INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN totp_on_fleet INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN totp_on_sensitive INTEGER NOT NULL DEFAULT 1;
ALTER TABLE users ADD COLUMN pin_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN pin_len INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN idle_lock_minutes INTEGER NOT NULL DEFAULT 15;

-- Preserve existing TOTP enrollments as configured.
UPDATE users SET totp_configured = 1 WHERE totp_secret != '';

ALTER TABLE sessions ADD COLUMN last_activity_at DATETIME;
ALTER TABLE sessions ADD COLUMN locked_at DATETIME;
ALTER TABLE sessions ADD COLUMN pin_failed_attempts INTEGER NOT NULL DEFAULT 0;

UPDATE sessions SET last_activity_at = created_at WHERE last_activity_at IS NULL;
