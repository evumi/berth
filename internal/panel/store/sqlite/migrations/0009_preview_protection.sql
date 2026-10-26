-- Preview protection and toolbar (ARCHITECTURE "Preview protection and toolbar").
-- Previews are protected by default, existing projects included; production is not.
ALTER TABLE projects ADD COLUMN protect_previews INTEGER NOT NULL DEFAULT 1;
ALTER TABLE projects ADD COLUMN protect_production INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN protect_forward_user INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN toolbar_previews INTEGER NOT NULL DEFAULT 1;
ALTER TABLE projects ADD COLUMN toolbar_production INTEGER NOT NULL DEFAULT 0;

-- Share links: signed tokens are never stored, only what revocation and the list need.
CREATE TABLE share_links (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    host           TEXT NOT NULL,
    created_by     TEXT NOT NULL,
    created_at     INTEGER NOT NULL,
    expires_at     INTEGER NOT NULL,
    revoked_at     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX share_links_env ON share_links(org_id, environment_id, created_at);
CREATE INDEX share_links_revoked ON share_links(revoked_at, expires_at);
