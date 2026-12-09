-- Why a serving instance is not healthy (a withdrawn runtime probe, a spent restart budget, a
-- container stopped outside Berth). Empty: nothing is wrong. The lifecycle state stays
-- "healthy"; the API and the console show the instance as unhealthy while this is set.
ALTER TABLE instances ADD COLUMN health_reason TEXT NOT NULL DEFAULT '';
