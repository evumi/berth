-- When a member paused the service (unix ns); 0 is not paused. Like deleting_at, INSERT and
-- UPDATE of a service never write it.
ALTER TABLE services ADD COLUMN paused_at INTEGER NOT NULL DEFAULT 0;
