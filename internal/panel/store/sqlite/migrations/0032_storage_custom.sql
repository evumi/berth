-- Existing dedicated S3 endpoints retain the platform certificate scope.
ALTER TABLE domains ADD COLUMN storage_custom BOOLEAN NOT NULL DEFAULT 0
    CHECK (storage_custom IN (0, 1) AND (storage_custom = 0 OR storage_endpoint = 1));
