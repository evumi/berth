-- OAuth grants for first-party clients such as the berth CLI (ARCHITECTURE §20). A grant is
-- one user's consent for one client: the scopes and orgs the user picked. Tokens hang off it
-- and only their SHA-256 is stored; revoking the grant deletes them.
CREATE TABLE oauth_grants (
    id                   TEXT PRIMARY KEY,
    user_id              TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    client_id            TEXT NOT NULL,
    device_name          TEXT NOT NULL DEFAULT '',
    -- space-separated
    scopes               TEXT NOT NULL,
    org_ids              TEXT NOT NULL,
    -- high-risk scopes stop working after this; 0 when none were granted
    high_risk_expires_at INTEGER NOT NULL DEFAULT 0,
    created_at           INTEGER NOT NULL,
    last_used_at         INTEGER NOT NULL DEFAULT 0,
    revoked_at           INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX oauth_grants_user ON oauth_grants(user_id, revoked_at);

CREATE TABLE oauth_tokens (
    token_hash BLOB PRIMARY KEY,
    grant_id   TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL CHECK (kind IN ('access', 'refresh')),
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    -- refresh tokens: set when rotated; presenting a used one revokes the grant
    used_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX oauth_tokens_grant ON oauth_tokens(grant_id);
CREATE INDEX oauth_tokens_expires ON oauth_tokens(expires_at);
