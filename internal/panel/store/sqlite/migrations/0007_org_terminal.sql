-- In-browser terminal: members may open terminals only when the owner allows it.
ALTER TABLE orgs ADD COLUMN terminal_for_members INTEGER NOT NULL DEFAULT 0;
