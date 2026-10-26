-- Platform-wide settings a platform admin changes at runtime (ARCHITECTURE §6 "Panel domain").
-- value is a JSON document owned by the package that reads it; key "panel_domain" today.
CREATE TABLE system_settings (
    key        TEXT PRIMARY KEY,
    value      BLOB NOT NULL,
    updated_at INTEGER NOT NULL
);
