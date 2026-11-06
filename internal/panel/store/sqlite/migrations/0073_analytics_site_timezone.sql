-- The timezone a site Berth creates in Evumi is reported in; empty leaves Evumi's default (UTC).
ALTER TABLE analytics_bindings ADD COLUMN site_timezone TEXT NOT NULL DEFAULT '';
ALTER TABLE analytics_auth_tx ADD COLUMN timezone TEXT NOT NULL DEFAULT '';
