-- The version of the Tailscale client on a node, from Hello and heartbeats; '' when unknown.
ALTER TABLE nodes ADD COLUMN tailscale_version TEXT NOT NULL DEFAULT '';
-- Memory of the mesh's Headscale. NULL: the node runs none, or its agent does not report it.
ALTER TABLE node_metrics ADD COLUMN headscale_mb INTEGER;
