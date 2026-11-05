-- Marks the Evumi app of an install made before service analytics (docs/evumi-analytics/UPGRADE.md).
-- Per project: exactly one DuckDB service with handoff evumi-v1 (the analytics service), and exactly one
-- other service whose image repository is ghcr.io/evumi/evumi (object-storage tags included). Anything
-- else stays unmarked for the owner to set by hand. Every join is on org_id, and the update only
-- touches unmarked rows, so re-running it changes nothing.
WITH handoff AS (
    SELECT org_id, project_id, MIN(id) AS duckdb_id
    FROM services
    WHERE deleting_at = 0 AND json_valid(duckdb) AND json_extract(duckdb, '$.handoff') = 'evumi-v1'
    GROUP BY org_id, project_id
    HAVING COUNT(*) = 1
),
candidates AS (
    SELECT s.org_id, s.project_id, s.id
    FROM services s
    JOIN handoff h ON h.org_id = s.org_id AND h.project_id = s.project_id AND s.id <> h.duckdb_id
    WHERE s.deleting_at = 0 AND json_valid(s.source) AND (
        json_extract(s.source, '$.image') = 'ghcr.io/evumi/evumi'
        OR json_extract(s.source, '$.image') LIKE 'ghcr.io/evumi/evumi:%'
        OR json_extract(s.source, '$.image') LIKE 'ghcr.io/evumi/evumi@%')
),
single AS (
    SELECT org_id, project_id, MIN(id) AS id
    FROM candidates
    GROUP BY org_id, project_id
    HAVING COUNT(*) = 1
)
UPDATE services SET integration = 'evumi'
WHERE integration = '' AND EXISTS (
    SELECT 1 FROM single WHERE single.org_id = services.org_id AND single.id = services.id);
