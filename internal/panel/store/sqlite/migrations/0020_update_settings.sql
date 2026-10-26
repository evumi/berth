-- Self-update settings (ARCHITECTURE §19): one row. The GitHub token is sealed with the master
-- key (AAD system:update-github-token); only its last 4 characters are ever shown.
CREATE TABLE update_settings (
    id           INTEGER PRIMARY KEY CHECK (id = 1),
    auto_upgrade INTEGER NOT NULL DEFAULT 0,
    window_start TEXT NOT NULL DEFAULT '03:00',
    window_end   TEXT NOT NULL DEFAULT '05:00',
    prerelease   INTEGER NOT NULL DEFAULT 0,
    token_cipher BLOB,
    token_nonce  BLOB,
    token_last4  TEXT NOT NULL DEFAULT '',
    updated_at   INTEGER NOT NULL
);
