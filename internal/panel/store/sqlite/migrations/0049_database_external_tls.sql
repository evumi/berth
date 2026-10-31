-- TLS for database external access: a self-signed certificate per database (never the panel
-- CA). The key is sealed by internal/panel/secrets; tls_hosts is a JSON array of the names and
-- IPs the certificate covers.
ALTER TABLE database_external_access ADD COLUMN tls INTEGER NOT NULL DEFAULT 0;
ALTER TABLE database_external_access ADD COLUMN tls_cert_pem TEXT NOT NULL DEFAULT '';
ALTER TABLE database_external_access ADD COLUMN tls_key_sealed BLOB;
ALTER TABLE database_external_access ADD COLUMN tls_hosts TEXT NOT NULL DEFAULT '[]';
