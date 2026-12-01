-- Capability RBAC (owner/eng/qa/viewer), membership access_scope, and per-project memberships.

ALTER TABLE memberships DROP CONSTRAINT IF EXISTS memberships_role_check;
UPDATE memberships SET role = 'eng' WHERE role = 'member';
ALTER TABLE memberships ADD CONSTRAINT memberships_role_check CHECK (role IN ('owner', 'eng', 'qa', 'viewer'));
ALTER TABLE memberships ADD COLUMN access_scope TEXT NOT NULL DEFAULT 'all_projects' CHECK (access_scope IN ('all_projects', 'selected_projects'));

ALTER TABLE invitations DROP CONSTRAINT IF EXISTS invitations_role_check;
UPDATE invitations SET role = 'eng' WHERE role = 'member';
ALTER TABLE invitations ADD CONSTRAINT invitations_role_check CHECK (role IN ('owner', 'eng', 'qa', 'viewer'));
ALTER TABLE invitations ADD COLUMN access_scope TEXT NOT NULL DEFAULT 'all_projects' CHECK (access_scope IN ('all_projects', 'selected_projects'));
ALTER TABLE invitations ADD COLUMN project_grants TEXT NOT NULL DEFAULT '[]';

UPDATE release_policies
SET policy = replace(replace(policy, '"deployers":"member"', '"deployers":"eng"'), '"approvers":"member"', '"approvers":"eng"')
WHERE policy LIKE '%"member"%';

CREATE TABLE project_memberships (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role       TEXT NOT NULL CHECK (role IN ('admin', 'eng', 'qa', 'viewer')),
    created_by TEXT NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    PRIMARY KEY (org_id, project_id, user_id)
);
CREATE INDEX project_memberships_user ON project_memberships(org_id, user_id);
CREATE INDEX project_memberships_project ON project_memberships(org_id, project_id);

ALTER TABLE machine_tokens DROP CONSTRAINT IF EXISTS machine_tokens_role_check;
UPDATE machine_tokens SET role = 'eng' WHERE role = 'member';
ALTER TABLE machine_tokens ADD CONSTRAINT machine_tokens_role_check CHECK (role IN ('eng', 'qa', 'viewer'));
