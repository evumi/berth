-- Sandbox review hardening: project-scoped snapshots, durable per-sandbox token revocations,
-- and window_start index for usage slice pruning.

ALTER TABLE sandbox_snapshots ADD COLUMN project_id TEXT NOT NULL DEFAULT '';
CREATE INDEX sandbox_snapshots_org_project_created ON sandbox_snapshots(org_id, project_id, created_at DESC);

CREATE TABLE sandbox_revoked_jtis (
    jti        TEXT PRIMARY KEY,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    sandbox_id TEXT NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX sandbox_revoked_jtis_exp ON sandbox_revoked_jtis(expires_at);

CREATE INDEX sandbox_usage_slices_win ON sandbox_usage_slices(window_start);
