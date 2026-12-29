-- GitHub Actions deploy trusts and the short-lived grants (bdg_) exchanged for them.
-- Grants are stored only as SHA-256 hashes and go away with their trust.

CREATE TABLE deploy_trusts (
    id                  TEXT PRIMARY KEY,
    org_id              TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id          TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    service_id          TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id      TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    repository_id       TEXT NOT NULL,
    repository_owner_id TEXT NOT NULL DEFAULT '',
    repository          TEXT NOT NULL DEFAULT '',
    ref                 TEXT NOT NULL DEFAULT '',
    github_environment  TEXT NOT NULL DEFAULT '',
    created_by          TEXT NOT NULL,
    created_at          INTEGER NOT NULL,
    last_used_at        INTEGER NOT NULL DEFAULT 0,
    CHECK (ref <> '' OR github_environment <> '')
);
CREATE UNIQUE INDEX deploy_trusts_target ON deploy_trusts(org_id, service_id, environment_id, repository_id, ref, github_environment);

CREATE TABLE deploy_grants (
    id         TEXT PRIMARY KEY,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    trust_id   TEXT NOT NULL REFERENCES deploy_trusts(id) ON DELETE CASCADE,
    token_hash BLOB NOT NULL UNIQUE,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);
CREATE INDEX deploy_grants_trust ON deploy_grants(trust_id);
CREATE INDEX deploy_grants_expiry ON deploy_grants(expires_at);
