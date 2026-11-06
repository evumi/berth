-- Account security (ARCHITECTURE "Account security"): step-up time per session, passkeys,
-- SSO identities and short-lived sign-in flows. All system tables: users are not tenant data.

-- When the session last proved the user's identity (sign-in or step-up); 0 = created_at.
ALTER TABLE sessions ADD COLUMN auth_at INTEGER NOT NULL DEFAULT 0;

-- The WebAuthn user handle: random, never the user id or email (authenticators may show it).
CREATE TABLE webauthn_handles (
    user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    handle  BLOB NOT NULL UNIQUE
);

CREATE TABLE passkeys (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id   BLOB NOT NULL UNIQUE,
    name            TEXT NOT NULL,
    rp_id           TEXT NOT NULL,
    credential      BLOB NOT NULL,
    sign_count      INTEGER NOT NULL DEFAULT 0,
    transports      TEXT NOT NULL DEFAULT '',
    backup_eligible INTEGER NOT NULL DEFAULT 0,
    backup_state    INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    last_used_at    INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX passkeys_user ON passkeys(user_id);

-- Identity key is (provider, issuer, subject), never the email.
CREATE TABLE sso_identities (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    provider     TEXT NOT NULL CHECK (provider IN ('google', 'oidc')),
    issuer       TEXT NOT NULL,
    subject      TEXT NOT NULL,
    email        TEXT NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    last_used_at INTEGER NOT NULL DEFAULT 0,
    UNIQUE (provider, issuer, subject),
    UNIQUE (user_id, provider)
);

CREATE TABLE auth_flows (
    id_hash      BLOB PRIMARY KEY,
    kind         TEXT NOT NULL,
    user_id      TEXT NOT NULL DEFAULT '',
    session_hash BLOB,
    binding_hash BLOB,
    data         BLOB NOT NULL,
    expires_at   INTEGER NOT NULL
);
CREATE INDEX auth_flows_expires ON auth_flows(expires_at);
