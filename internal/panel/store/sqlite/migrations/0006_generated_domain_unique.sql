-- At most one generated (platform) hostname per service and environment. Concurrent deployment
-- requests could create two; keep the oldest of any existing duplicates.
DELETE FROM domains WHERE generated = 1 AND id NOT IN (
    SELECT id FROM (
        SELECT id, ROW_NUMBER() OVER (PARTITION BY service_id, environment_id ORDER BY created_at, id) AS n
        FROM domains WHERE generated = 1
    ) WHERE n = 1
);
CREATE UNIQUE INDEX domains_one_generated ON domains(service_id, environment_id) WHERE generated = 1;
