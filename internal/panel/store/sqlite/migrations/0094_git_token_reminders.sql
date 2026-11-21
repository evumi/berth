-- Last token-expiry reminder sent for a Git connection: 0 none, 14 or 3 (days left), -1 expired.
ALTER TABLE git_connections ADD COLUMN token_reminder_stage INTEGER NOT NULL DEFAULT 0;
