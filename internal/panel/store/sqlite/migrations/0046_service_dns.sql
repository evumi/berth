-- DNS identities do not replace service IDs, foreign keys, volumes or secret references.
ALTER TABLE services ADD COLUMN dns_label TEXT NOT NULL DEFAULT ''
 CHECK (dns_label = '' OR (length(dns_label) <= 63 AND dns_label GLOB 'svc-*-??????' AND dns_label NOT GLOB '*[^a-z0-9-]*'));
CREATE UNIQUE INDEX services_dns_label ON services(dns_label) WHERE dns_label <> '';
CREATE TRIGGER services_dns_label_immutable BEFORE UPDATE OF dns_label ON services
WHEN OLD.dns_label <> '' AND NEW.dns_label <> OLD.dns_label
BEGIN
 SELECT RAISE(ABORT, 'service DNS label is immutable');
END;
ALTER TABLE instances ADD COLUMN service_dns_label TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN short_service_dns INTEGER NOT NULL DEFAULT 0 CHECK (short_service_dns IN (0,1));
