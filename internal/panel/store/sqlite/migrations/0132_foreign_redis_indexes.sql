-- Redis indexes of an org-shared database that were given to an application of another project.
-- Unlinking leaves the keys in place, so the row outlives the link, the application and its
-- project (no foreign key on project_id): it decides who may open the index.
CREATE TABLE foreign_redis_indexes (
    org_id      TEXT NOT NULL,
    database_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    redis_db    INTEGER NOT NULL,
    project_id  TEXT NOT NULL,
    PRIMARY KEY (database_id, redis_db)
);
INSERT INTO foreign_redis_indexes(org_id, database_id, redis_db, project_id)
SELECT l.org_id, l.database_id, l.redis_db, MIN(a.project_id)
FROM service_links l
JOIN services d ON d.id = l.database_id
JOIN services a ON a.id = l.service_id
WHERE l.redis_db > 0 AND a.project_id <> d.project_id
GROUP BY l.org_id, l.database_id, l.redis_db;
