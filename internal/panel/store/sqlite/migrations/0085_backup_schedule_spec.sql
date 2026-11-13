-- Backup schedules beyond "daily at an UTC hour" (issue #125): spec is the JSON schedule
-- (frequency, times, timezone, retention; see backups.Schedule). Rows from before keep spec ''
-- and are read as daily at hour:00 UTC, so nothing is rewritten. hour stays the enabled flag
-- (-1 off) that the scheduler's query filters on.
ALTER TABLE backup_schedules ADD COLUMN spec TEXT NOT NULL DEFAULT '';
