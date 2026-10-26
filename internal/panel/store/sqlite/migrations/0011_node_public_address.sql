-- A platform admin's override of a node's public address (IP or DNS name), shown as the host of
-- database external access. Agents never write it.
ALTER TABLE nodes ADD COLUMN public_address TEXT NOT NULL DEFAULT '';
