-- Where a Git service's image is built (core.Build); '' = on a Berth node.
ALTER TABLE services ADD COLUMN build TEXT NOT NULL DEFAULT '';
-- Whether a push to the service's branch deploys production ('auto') or waits for a member.
ALTER TABLE services ADD COLUMN production_deploy TEXT NOT NULL DEFAULT 'auto';
-- The executor a deployment was queued with; '' = berth.
ALTER TABLE deployments ADD COLUMN build_executor TEXT NOT NULL DEFAULT '';

-- One GitHub Actions build per deployment. Callbacks are checked against these columns only.
CREATE TABLE remote_builds (
    id              TEXT PRIMARY KEY,
    org_id          TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    deployment_id   TEXT NOT NULL UNIQUE REFERENCES deployments(id) ON DELETE CASCADE,
    service_id      TEXT NOT NULL,
    environment_id  TEXT NOT NULL,
    trigger         TEXT NOT NULL,
    repo_id         INTEGER NOT NULL,
    owner_id        INTEGER NOT NULL DEFAULT 0,
    installation_id INTEGER NOT NULL DEFAULT 0,
    repo            TEXT NOT NULL DEFAULT '',
    workflow_path   TEXT NOT NULL,
    dispatch_ref    TEXT NOT NULL DEFAULT '',
    source_sha      TEXT NOT NULL,
    pr_number       INTEGER NOT NULL DEFAULT 0,
    head_sha        TEXT NOT NULL DEFAULT '',
    merge_sha       TEXT NOT NULL DEFAULT '',
    built_sha       TEXT NOT NULL DEFAULT '',
    fork            INTEGER NOT NULL DEFAULT 0,
    run_id          INTEGER NOT NULL DEFAULT 0,
    run_attempt     INTEGER NOT NULL DEFAULT 0,
    run_url         TEXT NOT NULL DEFAULT '',
    runner_env      TEXT NOT NULL DEFAULT '',
    image_repo      TEXT NOT NULL,
    image_digest    TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL,
    error           TEXT NOT NULL DEFAULT '',
    deadline_at     INTEGER NOT NULL,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX remote_builds_open ON remote_builds(status) WHERE status IN ('dispatching','queued','in_progress','artifact_ready');
CREATE INDEX remote_builds_run ON remote_builds(run_id) WHERE run_id <> 0;
CREATE INDEX remote_builds_external ON remote_builds(org_id, repo_id, source_sha) WHERE trigger = 'external';

-- OIDC token ids already accepted by the build callback (replay protection), until they expire.
CREATE TABLE remote_build_tokens (
    jti        TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL
);

-- Credentials to pull private images (GHCR packages, Docker Hub, any OCI registry).
CREATE TABLE registry_credentials (
    id         TEXT PRIMARY KEY,
    org_id     TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    server     TEXT NOT NULL,
    username   TEXT NOT NULL,
    password   BLOB NOT NULL, -- sealed (secrets.Box, purpose registry-credential)
    nonce      BLOB NOT NULL,
    last4      TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (org_id, name)
);
