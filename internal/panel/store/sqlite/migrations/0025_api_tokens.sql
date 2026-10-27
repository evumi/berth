-- Project API tokens (docs/API.md "API tokens"): bearer secrets for the Cloudflare-compatible
-- queue API on the panel, one environment each. Only the secret's SHA-256 is stored.
CREATE TABLE api_tokens (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id     TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    name           TEXT NOT NULL,
    -- space-separated: queues:send, queues:consume
    permissions    TEXT NOT NULL,
    prefix         TEXT NOT NULL,
    token_hash     BLOB NOT NULL UNIQUE,
    created_by     TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    expires_at     INTEGER NOT NULL DEFAULT 0,
    last_used_at   INTEGER NOT NULL DEFAULT 0,
    revoked_at     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX api_tokens_org ON api_tokens(org_id, project_id);
