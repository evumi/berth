-- core.Autoscale as JSON; '' is a fixed replica count.
ALTER TABLE services ADD COLUMN autoscale TEXT NOT NULL DEFAULT '';
-- Every change of a service's replica count outside a release, and autoscale decisions that
-- could not be carried out (blocked).
CREATE TABLE scale_events (
 id TEXT PRIMARY KEY,
 org_id TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
 service_id TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
 environment_id TEXT NOT NULL,
 deployment_id TEXT NOT NULL DEFAULT '',
 from_replicas INTEGER NOT NULL,
 to_replicas INTEGER NOT NULL,
 actor TEXT NOT NULL,
 reason TEXT NOT NULL DEFAULT '',
 blocked INTEGER NOT NULL DEFAULT 0,
 at INTEGER NOT NULL
);
CREATE INDEX scale_events_service ON scale_events(org_id, service_id, at);
CREATE INDEX scale_events_at ON scale_events(at);
