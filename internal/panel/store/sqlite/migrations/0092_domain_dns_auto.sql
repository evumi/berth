-- Automatic DNS records for custom domains. dns_auto is the JSON of core.DomainDNSAuto ('' is
-- none); like dns_state, UpdateDomain never writes it.
ALTER TABLE domains ADD COLUMN dns_auto TEXT NOT NULL DEFAULT '';

-- Records Berth created in an organization's zone. They outlive the domain row so a deleted
-- domain's records are still removed from the provider.
CREATE TABLE domain_dns_records (
    org_id      TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    hostname    TEXT NOT NULL,
    provider_id TEXT NOT NULL,
    zone        TEXT NOT NULL,
    type        TEXT NOT NULL,
    value       TEXT NOT NULL,
    record_id   TEXT NOT NULL,
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (org_id, provider_id, record_id)
);
CREATE INDEX domain_dns_records_host ON domain_dns_records(org_id, hostname);
