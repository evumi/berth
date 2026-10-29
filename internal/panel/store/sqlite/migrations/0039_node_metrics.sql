-- Node memory by owner, 1-minute points, pruned with metrics after 7 days. detailed = 0: the
-- agent sent no breakdown (older agent), so only mem_total_mb and mem_used_mb (and panel_mb on
-- the control node) are known.
CREATE TABLE node_metrics (
    node_id         TEXT NOT NULL,
    at              INTEGER NOT NULL,
    detailed        INTEGER NOT NULL DEFAULT 0,
    mem_total_mb    INTEGER NOT NULL DEFAULT 0,
    mem_used_mb     INTEGER NOT NULL DEFAULT 0,
    workloads_mb    INTEGER NOT NULL DEFAULT 0,
    buildkit_mb     INTEGER NOT NULL DEFAULT 0,
    ingress_mb      INTEGER NOT NULL DEFAULT 0,
    proxies_mb      INTEGER NOT NULL DEFAULT 0,
    registry_mb     INTEGER NOT NULL DEFAULT 0,
    agent_mb        INTEGER NOT NULL DEFAULT 0,
    panel_mb        INTEGER NOT NULL DEFAULT 0,
    system_other_mb INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (node_id, at)
) WITHOUT ROWID;
CREATE INDEX node_metrics_at ON node_metrics(at);
