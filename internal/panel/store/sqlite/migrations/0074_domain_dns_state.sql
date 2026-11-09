-- The last DNS verification of a custom domain (JSON core.DomainDNS); empty until checked.
ALTER TABLE domains ADD COLUMN dns_state TEXT NOT NULL DEFAULT '';
