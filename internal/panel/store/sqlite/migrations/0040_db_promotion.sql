-- An unanswered promotion must never cause the former primary to be made writable.
ALTER TABLE db_members ADD COLUMN promotion_pending INTEGER NOT NULL DEFAULT 0;

