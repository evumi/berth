-- Acknowledging an incident (store.AlertIncident). evidence_at is the newest thing the open
-- incident was seen firing on (node_flapping: the newest counted drop; 0 for kinds that have
-- none). An acknowledgement keeps who, when and the evidence it covers in ack_evidence_at;
-- newer evidence sets reopened_at, which ends its effect but keeps it on record, and counts in
-- reopens over the incident's life.
ALTER TABLE alert_incidents ADD COLUMN evidence_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_incidents ADD COLUMN acknowledged_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_incidents ADD COLUMN acknowledged_by TEXT NOT NULL DEFAULT '';
ALTER TABLE alert_incidents ADD COLUMN acknowledged_name TEXT NOT NULL DEFAULT '';
ALTER TABLE alert_incidents ADD COLUMN ack_evidence_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_incidents ADD COLUMN reopened_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE alert_incidents ADD COLUMN reopens INTEGER NOT NULL DEFAULT 0;
