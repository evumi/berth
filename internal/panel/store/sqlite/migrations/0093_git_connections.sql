-- GitLab and Gitea connections: an instance URL and an access token per org. Repository ids are
-- unique only within one connection, so every repository key gains the connection id ('' for
-- GitHub, whose ids are global).
CREATE TABLE git_connections (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    provider         TEXT NOT NULL,
    base_url         TEXT NOT NULL,
    name             TEXT NOT NULL DEFAULT '',
    account          TEXT NOT NULL DEFAULT '',
    token_last4      TEXT NOT NULL DEFAULT '',
    token_expires_at INTEGER NOT NULL DEFAULT 0,
    status           TEXT NOT NULL DEFAULT 'ok',
    problem          TEXT NOT NULL DEFAULT '',
    created_by       TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL,
    token_cipher     BLOB NOT NULL,
    token_nonce      BLOB NOT NULL,
    webhook_cipher   BLOB NOT NULL,
    webhook_nonce    BLOB NOT NULL
);
CREATE INDEX git_connections_org ON git_connections(org_id);

-- Webhooks Berth created on repositories, removed when the last service disconnects.
CREATE TABLE git_repo_hooks (
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    connection_id TEXT NOT NULL REFERENCES git_connections(id) ON DELETE CASCADE,
    repo_id       INTEGER NOT NULL,
    hook_id       INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    PRIMARY KEY (connection_id, repo_id)
);
CREATE INDEX git_repo_hooks_org ON git_repo_hooks(org_id);

ALTER TABLE services ADD COLUMN git_connection_id TEXT NOT NULL DEFAULT '';
ALTER TABLE services ADD COLUMN git_repo_id INTEGER NOT NULL DEFAULT 0;
CREATE INDEX services_git_repo ON services(org_id, git_connection_id, git_repo_id) WHERE git_connection_id <> '';

ALTER TABLE environments ADD COLUMN pr_connection_id TEXT NOT NULL DEFAULT '';
DROP INDEX environments_preview_pr;
CREATE UNIQUE INDEX environments_preview_pr ON environments(project_id, pr_connection_id, pr_repo_id, pr_number)
    WHERE kind = 'preview' AND pr_repo_id <> 0;

ALTER TABLE preview_links ADD COLUMN connection_id TEXT NOT NULL DEFAULT '';

CREATE TABLE git_push_heads (
    org_id        TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    connection_id TEXT NOT NULL DEFAULT '',
    repo_id       INTEGER NOT NULL,
    branch        TEXT NOT NULL,
    sha           TEXT NOT NULL,
    pushed_at     INTEGER NOT NULL,
    PRIMARY KEY (org_id, connection_id, repo_id, branch)
);
INSERT INTO git_push_heads(org_id, connection_id, repo_id, branch, sha, pushed_at)
    SELECT org_id, '', repo_id, branch, sha, pushed_at FROM github_push_heads;
DROP TABLE github_push_heads;
