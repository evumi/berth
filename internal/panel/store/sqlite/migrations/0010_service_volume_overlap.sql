-- A service with volumes may opt into zero-downtime deploys: two copies mount its volumes at once.
ALTER TABLE services ADD COLUMN volume_overlap INTEGER NOT NULL DEFAULT 0;
