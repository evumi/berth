-- Optional TOTP two-factor sign-in (ARCHITECTURE "Account security"). System tables: users are
-- not tenant data. The shared secret is sealed with the panel master key; the recovery codes are
-- stored only as hashes.

-- One row per user. enabled = 0 is an enrollment that has not been confirmed with a code yet;
-- it never takes part in sign-in. last_step is the newest time step a code was accepted for
-- (replay protection).
CREATE TABLE user_totp (
    user_id    TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    secret     BLOB NOT NULL,
    nonce      BLOB NOT NULL,
    enabled    INTEGER NOT NULL DEFAULT 0,
    last_step  INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    enabled_at INTEGER NOT NULL DEFAULT 0
);

-- One-time recovery codes. A used code keeps its row (used_at) so the account page can count
-- what is left.
CREATE TABLE user_recovery_codes (
    user_id   TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    code_hash BLOB NOT NULL,
    used_at   INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, code_hash)
);
