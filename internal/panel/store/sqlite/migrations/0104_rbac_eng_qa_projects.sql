-- Capability RBAC (owner/eng/qa/viewer), membership access_scope, and per-project memberships.

CREATE TABLE memberships_new (
    org_id       TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role         TEXT NOT NULL CHECK (role IN ('owner', 'eng', 'qa', 'viewer')),
    created_at   INTEGER NOT NULL,
    access_scope TEXT NOT NULL DEFAULT 'all_projects' CHECK (access_scope IN ('all_projects', 'selected_projects')),
    PRIMARY KEY (org_id, user_id)
);
INSERT INTO memberships_new (org_id, user_id, role, created_at, access_scope)
SELECT org_id, user_id, CASE WHEN role = 'member' THEN 'eng' ELSE role END, created_at, 'all_projects'
FROM memberships;
DROP TABLE memberships;
ALTER TABLE memberships_new RENAME TO memberships;
CREATE INDEX memberships_user ON memberships(user_id);

CREATE TABLE invitations_new (
    id             TEXT PRIMARY KEY,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    email          TEXT NOT NULL COLLATE NOCASE,
    role           TEXT NOT NULL CHECK (role IN ('owner', 'eng', 'qa', 'viewer')),
    token_hash     BLOB NOT NULL UNIQUE,
    status         TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'accepted', 'revoked')),
    created_at     INTEGER NOT NULL,
    expires_at     INTEGER NOT NULL,
    access_scope   TEXT NOT NULL DEFAULT 'all_projects' CHECK (access_scope IN ('all_projects', 'selected_projects')),
    project_grants TEXT NOT NULL DEFAULT '[]'
);
INSERT INTO invitations_new (id, org_id, email, role, token_hash, status, created_at, expires_at, access_scope, project_grants)
SELECT id, org_id, email, CASE WHEN role = 'member' THEN 'eng' ELSE role END, token_hash, status, created_at, expires_at, 'all_projects', '[]'
FROM invitations;
DROP TABLE invitations;
ALTER TABLE invitations_new RENAME TO invitations;
CREATE UNIQUE INDEX invitations_pending_email ON invitations(org_id, email) WHERE status = 'pending';

UPDATE release_policies
SET policy = replace(replace(policy, '"deployers":"member"', '"deployers":"eng"'), '"approvers":"member"', '"approvers":"eng"')
WHERE policy LIKE '%"member"%';

CREATE TABLE project_memberships (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('admin', 'eng', 'qa', 'viewer')),
    created_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (org_id, project_id, user_id)
);
CREATE INDEX project_memberships_user ON project_memberships(org_id, user_id);
CREATE INDEX project_memberships_project ON project_memberships(org_id, project_id);

CREATE TABLE machine_tokens_new (
    id               TEXT PRIMARY KEY,
    org_id           TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id       TEXT REFERENCES projects(id) ON DELETE CASCADE,
    name             TEXT NOT NULL,
    role             TEXT NOT NULL CHECK (role IN ('eng', 'qa', 'viewer')),
    scopes_json      TEXT NOT NULL,
    allow_cidrs_json TEXT NOT NULL DEFAULT '[]',
    token_hash       BLOB NOT NULL UNIQUE,
    token_last4      TEXT NOT NULL,
    expires_at       INTEGER NOT NULL,
    created_by       TEXT NOT NULL,
    created_at       INTEGER NOT NULL,
    last_used_at     INTEGER NOT NULL DEFAULT 0,
    revoked_at       INTEGER NOT NULL DEFAULT 0
);
INSERT INTO machine_tokens_new (id, org_id, project_id, name, role, scopes_json, allow_cidrs_json, token_hash, token_last4, expires_at, created_by, created_at, last_used_at, revoked_at)
SELECT id, org_id, project_id, name, CASE WHEN role = 'member' THEN 'eng' ELSE role END, scopes_json, allow_cidrs_json, token_hash, token_last4, expires_at, created_by, created_at, last_used_at, revoked_at
FROM machine_tokens;
DROP TABLE machine_tokens;
ALTER TABLE machine_tokens_new RENAME TO machine_tokens;
CREATE INDEX machine_tokens_org ON machine_tokens(org_id, created_at DESC);
