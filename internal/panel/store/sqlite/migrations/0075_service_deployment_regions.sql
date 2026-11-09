-- Deployment regions (ARCHITECTURE §10): an ordered allow-list of node regions; [] is Auto.
ALTER TABLE services ADD COLUMN deployment_regions TEXT NOT NULL DEFAULT '[]';
