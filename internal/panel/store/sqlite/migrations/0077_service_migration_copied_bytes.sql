-- How far a move's volume copy is: bytes of the volumes' archives that reached the destination
-- (core.ServiceMigration.CopiedBytes). The total is not known before the copy ends.
ALTER TABLE service_migrations ADD COLUMN copied_bytes INTEGER NOT NULL DEFAULT 0;
