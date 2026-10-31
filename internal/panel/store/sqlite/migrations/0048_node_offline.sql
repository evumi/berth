-- Taking a node out of service (admin-owned, like cordoned): where the move of its workloads
-- stands, a safe reason when it failed, and when it was requested (unix nanos, 0 = never).
ALTER TABLE nodes ADD COLUMN offline_state TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN offline_error TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN offline_at INTEGER NOT NULL DEFAULT 0;
