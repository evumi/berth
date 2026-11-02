CREATE TABLE node_edge_logs (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
 boot_id TEXT NOT NULL,
 sequence INTEGER NOT NULL,
 at INTEGER NOT NULL,
 received_at INTEGER NOT NULL,
 level TEXT NOT NULL,
 message TEXT NOT NULL,
 size_bytes INTEGER NOT NULL,
 UNIQUE(node_id, boot_id, sequence)
);
CREATE INDEX node_edge_logs_page ON node_edge_logs(node_id, id DESC);
CREATE INDEX node_edge_logs_level ON node_edge_logs(node_id, level, id DESC);
CREATE INDEX node_edge_logs_expiry ON node_edge_logs(node_id, received_at);
-- Checkpoints survive log expiry so an idle agent cannot reinsert expired events.
CREATE TABLE node_edge_log_cursors (
 node_id TEXT PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
 boot_id TEXT NOT NULL,
 sequence INTEGER NOT NULL
);
