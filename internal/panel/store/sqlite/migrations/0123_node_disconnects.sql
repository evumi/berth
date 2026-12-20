-- One row per time a node's control stream ended while it was the node's current one
-- (agentsrv). back_at is 0 until the node connects again. clean marks an orderly close (the
-- agent restarting or updating, the panel stopping), which is not a link drop.
CREATE TABLE node_disconnects (
    node_id TEXT NOT NULL,
    left_at INTEGER NOT NULL,
    back_at INTEGER NOT NULL DEFAULT 0,
    reason  TEXT NOT NULL DEFAULT '',
    path    TEXT NOT NULL DEFAULT '',
    clean   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, left_at)
);
CREATE INDEX node_disconnects_left_at ON node_disconnects(left_at);
