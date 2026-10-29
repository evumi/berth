CREATE TABLE github_outbox (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 key TEXT NOT NULL,
 kind TEXT NOT NULL,
 target_id TEXT NOT NULL,
 payload TEXT NOT NULL DEFAULT '',
 version INTEGER NOT NULL DEFAULT 1,
 claim TEXT NOT NULL DEFAULT '',
 lease_until INTEGER NOT NULL DEFAULT 0,
 next_attempt INTEGER NOT NULL DEFAULT 0,
 attempts INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id,key)
);
CREATE INDEX github_outbox_due ON github_outbox(next_attempt,lease_until);
CREATE TABLE github_deployments (
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 deployment_id TEXT NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
 installation_id INTEGER NOT NULL,
 repo_id INTEGER NOT NULL,
 repo TEXT NOT NULL,
 github_id INTEGER NOT NULL,
 PRIMARY KEY(org_id,deployment_id)
);
