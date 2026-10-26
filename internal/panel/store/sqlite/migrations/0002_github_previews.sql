-- P1 GitHub App + previews.

-- JSON []string: production variable keys copied into new preview environments.
ALTER TABLE projects ADD COLUMN preview_copy_keys TEXT NOT NULL DEFAULT '[]';

CREATE TABLE preview_links (
    environment_id  TEXT PRIMARY KEY REFERENCES environments(id) ON DELETE CASCADE,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    installation_id INTEGER NOT NULL DEFAULT 0,
    repo_id         INTEGER NOT NULL DEFAULT 0,
    repo_full_name  TEXT NOT NULL DEFAULT '',
    head_repo_id    INTEGER NOT NULL DEFAULT 0,
    comment_id      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX preview_links_org ON preview_links(org_id);

-- Webhook replay protection: X-GitHub-Delivery ids seen in the last 24 h.
CREATE TABLE github_deliveries (
    id TEXT PRIMARY KEY,
    at INTEGER NOT NULL
);
CREATE INDEX github_deliveries_at ON github_deliveries(at);

CREATE INDEX environments_preview ON environments(status) WHERE kind = 'preview';
