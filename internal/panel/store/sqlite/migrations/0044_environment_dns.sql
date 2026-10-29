-- Storage IDs stay unchanged, including all volume and secret references.
ALTER TABLE environments ADD COLUMN dns_code TEXT NOT NULL DEFAULT ''
  CHECK (dns_code = '' OR (length(dns_code) = 6 AND dns_code NOT GLOB '*[^a-z2-7]*'));
CREATE UNIQUE INDEX environments_dns_code ON environments(dns_code) WHERE dns_code <> '';
CREATE TRIGGER environments_dns_code_immutable BEFORE UPDATE OF dns_code ON environments
WHEN OLD.dns_code <> '' AND NEW.dns_code <> OLD.dns_code
BEGIN
  SELECT RAISE(ABORT, 'environment DNS code is immutable');
END;

-- Old instances/agents must continue using legacy endpoints during rolling upgrades.
ALTER TABLE instances ADD COLUMN dns_code TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN short_environment_dns INTEGER NOT NULL DEFAULT 0 CHECK (short_environment_dns IN (0, 1));
