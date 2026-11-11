-- RFC 8707 audience of an OAuth grant: '' (the CLI and the /api/v1 API) or 'mcp' (only the
-- panel's /mcp endpoint, which dispatches into /api/v1 itself). Refresh keeps the grant, so
-- the audience survives token rotation.
ALTER TABLE oauth_grants ADD COLUMN resource TEXT NOT NULL DEFAULT '';
