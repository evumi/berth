-- libSQL databases authenticate clients with JWTs. Each environment of a libSQL database has an
-- Ed25519 key pair: the server gets the public key (a variable), the private key is sealed with
-- the org DEK here so the panel can mint tokens (backups, re-issue) without it ever becoming a
-- variable that is injected into a container.
CREATE TABLE database_signing_keys (
    service_id     TEXT NOT NULL REFERENCES services(id) ON DELETE CASCADE,
    environment_id TEXT NOT NULL REFERENCES environments(id) ON DELETE CASCADE,
    org_id         TEXT NOT NULL REFERENCES orgs(id) ON DELETE CASCADE,
    public_key     TEXT NOT NULL, -- base64url, no padding
    key_cipher     BLOB NOT NULL,
    key_nonce      BLOB NOT NULL,
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (service_id, environment_id)
);
CREATE INDEX database_signing_keys_org ON database_signing_keys(org_id);
