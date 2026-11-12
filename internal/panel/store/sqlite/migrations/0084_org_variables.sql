-- Organization variables: one encrypted value per (org, key) that services inherit below their
-- environment and service variables. Scope lists are JSON arrays of project and service IDs
-- (both empty: every project). IDs are kept, not cascaded, when a project or service is
-- deleted, so removing the last scoped target never widens a variable to the whole org.
-- Previews receive a value only when previews = 1 (AGENTS.md rule 7).
CREATE TABLE org_variables (
    id          TEXT PRIMARY KEY,
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    key         TEXT NOT NULL,
    ciphertext  BLOB NOT NULL,
    nonce       BLOB NOT NULL,
    last4       TEXT NOT NULL DEFAULT '',
    build_time  INTEGER NOT NULL DEFAULT 0,
    production  INTEGER NOT NULL DEFAULT 1,
    previews    INTEGER NOT NULL DEFAULT 0,
    project_ids TEXT NOT NULL DEFAULT '[]',
    service_ids TEXT NOT NULL DEFAULT '[]',
    updated_by  TEXT NOT NULL DEFAULT '',
    updated_at  INTEGER NOT NULL,
    UNIQUE (org_id, key)
);
