-- A send without a region goes to the nearest cell that has a consumer, when the queue asks for
-- it (docs/proposals/regional-platform-services.md, phase 2 of the queue routing). Off by
-- default: it moves messages across regions.
ALTER TABLE queues ADD COLUMN route_to_consumers INTEGER NOT NULL DEFAULT 0;
