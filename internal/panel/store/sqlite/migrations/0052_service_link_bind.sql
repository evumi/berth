-- Template-bound existing databases (ARCHITECTURE "template databases"). Existing links keep
-- env_prefix '' (an ordinary link, unaffected) and redis_db -1 (not a redis bind); nothing is
-- moved, merged or deleted by this migration.
ALTER TABLE service_links ADD COLUMN env_prefix TEXT NOT NULL DEFAULT '';
ALTER TABLE service_links ADD COLUMN isolated_db TEXT NOT NULL DEFAULT '';
ALTER TABLE service_links ADD COLUMN redis_db INTEGER NOT NULL DEFAULT -1;
