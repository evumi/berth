-- The ingress node's edge proxy (preview protection and toolbar) as its agent reports it in
-- Hello and Heartbeat: listening or not, and its loopback port (never a database external port).
ALTER TABLE nodes ADD COLUMN edge_proxy INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN edge_port INTEGER NOT NULL DEFAULT 0;
