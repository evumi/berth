CREATE TABLE node_disconnects (
    node_id TEXT NOT NULL,
    left_at BIGINT NOT NULL,
    back_at BIGINT NOT NULL DEFAULT 0,
    reason  TEXT NOT NULL DEFAULT '',
    path    TEXT NOT NULL DEFAULT '',
    clean   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, left_at)
);
CREATE INDEX node_disconnects_left_at ON node_disconnects(left_at);
