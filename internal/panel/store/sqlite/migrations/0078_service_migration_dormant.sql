-- Whether the service ran nothing when its move began (core.ServiceMigration.Dormant: a
-- sleeping preview). A move interrupted by a panel restart starts the service again only when
-- the move itself had stopped it.
ALTER TABLE service_migrations ADD COLUMN dormant INTEGER NOT NULL DEFAULT 0;
