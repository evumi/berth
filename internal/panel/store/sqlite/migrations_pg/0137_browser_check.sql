-- Hourly counts of what the browser check did in an environment. Counts only, kept 90 days.
CREATE TABLE browser_check_hourly (
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    hour_unix      BIGINT NOT NULL,
    kind           TEXT NOT NULL,
    count          BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (org_id, environment_id, hour_unix, kind)
);
CREATE INDEX browser_check_hourly_hour ON browser_check_hourly(hour_unix);
