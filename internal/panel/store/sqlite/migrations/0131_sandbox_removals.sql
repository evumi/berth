-- Sandboxes whose container and volume an explicit kill or delete gave up, until the node confirms
-- it removed them. The node may be offline at that moment, and the sandbox row may be deleted.
CREATE TABLE sandbox_removals (
    sandbox_id TEXT PRIMARY KEY,
    org_id     TEXT NOT NULL,
    node_id    TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    next_at    INTEGER NOT NULL
);
CREATE INDEX idx_sandbox_removals_node ON sandbox_removals(node_id);
CREATE INDEX idx_sandbox_removals_next ON sandbox_removals(next_at);
