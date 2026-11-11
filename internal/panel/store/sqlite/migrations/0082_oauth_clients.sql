-- OAuth clients that registered themselves (RFC 7591 dynamic client registration), such as
-- remote MCP clients. Public clients only: there is no secret. A client nobody has used for
-- 30 days is deleted. The Berth CLI and clients identified by a metadata document URL are not
-- stored here.
CREATE TABLE oauth_clients (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL DEFAULT '',
    client_uri    TEXT NOT NULL DEFAULT '',
    -- JSON array of exact redirect URIs
    redirect_uris TEXT NOT NULL,
    created_ip    TEXT NOT NULL DEFAULT '',
    created_at    INTEGER NOT NULL,
    last_used_at  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX oauth_clients_used ON oauth_clients(last_used_at, created_at);
