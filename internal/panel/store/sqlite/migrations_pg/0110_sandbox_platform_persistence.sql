-- Sandbox platform persistence, read-only workspace, scoped token epoch,
-- host-side egress proxy secrets, memory checkpoints, and storage quotas
-- (docs/proposals/sandbox-platform.md).

ALTER TABLE orgs ADD COLUMN max_paused_sandboxes BIGINT NOT NULL DEFAULT 0;
ALTER TABLE orgs ADD COLUMN max_sandbox_storage_gb BIGINT NOT NULL DEFAULT 0;

ALTER TABLE sandboxes ADD COLUMN storage_mode TEXT NOT NULL DEFAULT 'tmpfs';
ALTER TABLE sandboxes ADD COLUMN workspace_mode TEXT NOT NULL DEFAULT 'workspace-write';
ALTER TABLE sandboxes ADD COLUMN lifecycle_mode TEXT NOT NULL DEFAULT 'ephemeral';
ALTER TABLE sandboxes ADD COLUMN idle_action TEXT NOT NULL DEFAULT 'kill';
ALTER TABLE sandboxes ADD COLUMN volume_name TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN external_user_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN token_epoch BIGINT NOT NULL DEFAULT 1;
ALTER TABLE sandboxes ADD COLUMN checkpoint_state TEXT NOT NULL DEFAULT 'none';
ALTER TABLE sandboxes ADD COLUMN checkpoint_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN checkpoint_key TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN checkpoint_size_bytes BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ADD COLUMN checkpoint_cpu_sig TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN last_metered_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sandboxes ADD COLUMN egress_secrets_ciphertext BYTEA NOT NULL DEFAULT '\x'::bytea;
ALTER TABLE sandboxes ADD COLUMN egress_secrets_nonce BYTEA NOT NULL DEFAULT '\x'::bytea;
ALTER TABLE sandboxes ADD COLUMN egress_secrets_meta_json TEXT NOT NULL DEFAULT '[]';

CREATE INDEX sandboxes_org_project_created ON sandboxes(org_id, project_id, created_at DESC);
CREATE INDEX sandboxes_org_extuser ON sandboxes(org_id, external_user_id);
