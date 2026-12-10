-- Demo mode showcase protection: protected projects are skipped by the demo TTL sweeper
-- and presented read-only to non-platform-admins.
ALTER TABLE projects ADD COLUMN demo_protected BIGINT NOT NULL DEFAULT 0;
