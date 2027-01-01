-- Platform admins may lift demo mode's sandbox limits for one organization.
ALTER TABLE orgs ADD COLUMN demo_sandbox_exempt BIGINT NOT NULL DEFAULT 0;
