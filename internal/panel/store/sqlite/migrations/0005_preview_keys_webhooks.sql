-- Preview environments are keyed by (project, base repository, PR number): PR numbers are per
-- repository, so a project with services from two repositories has two PR #5s.
ALTER TABLE environments ADD COLUMN pr_repo_id INTEGER NOT NULL DEFAULT 0;
UPDATE environments SET pr_repo_id = COALESCE((SELECT repo_id FROM preview_links l WHERE l.environment_id = environments.id), 0)
    WHERE kind = 'preview';
CREATE UNIQUE INDEX environments_preview_pr ON environments(project_id, pr_repo_id, pr_number)
    WHERE kind = 'preview' AND pr_repo_id <> 0;

-- Webhook replay protection: also by SHA-256 of the signed body, and a delivery is only "done"
-- once processed (a failed one is forgotten so a GitHub redelivery runs it again).
ALTER TABLE github_deliveries ADD COLUMN body_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE github_deliveries ADD COLUMN state TEXT NOT NULL DEFAULT 'done';
CREATE INDEX github_deliveries_body ON github_deliveries(body_sha256);

-- Latest processed push per (org, repository, branch): older pushes (replays of old signed
-- bodies) are ignored.
CREATE TABLE github_push_heads (
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    repo_id    INTEGER NOT NULL,
    branch     TEXT NOT NULL,
    sha        TEXT NOT NULL,
    pushed_at  INTEGER NOT NULL,
    PRIMARY KEY (org_id, repo_id, branch)
);
