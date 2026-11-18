-- The container engine a node's agent drives ("docker" or "podman") and its version, from
-- Hello. Existing nodes and agents that do not report one are Docker nodes.
ALTER TABLE nodes ADD COLUMN container_engine TEXT NOT NULL DEFAULT 'docker';
ALTER TABLE nodes ADD COLUMN engine_version TEXT NOT NULL DEFAULT '';
