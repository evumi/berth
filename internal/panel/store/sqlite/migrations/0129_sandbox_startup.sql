-- Startup process of a sandbox: argv, cwd, restart policy and env metadata as JSON ('' when none).
-- The env values are sealed like the sandbox's own env.
ALTER TABLE sandboxes ADD COLUMN startup_json TEXT NOT NULL DEFAULT '';
ALTER TABLE sandboxes ADD COLUMN startup_env_ciphertext BLOB NOT NULL DEFAULT x'';
ALTER TABLE sandboxes ADD COLUMN startup_env_nonce BLOB NOT NULL DEFAULT x'';
