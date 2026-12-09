-- The user the container runs as (compose `user:`): uid[:gid] or names as the image defines
-- them. Empty: the image's USER.
ALTER TABLE services ADD COLUMN run_user TEXT NOT NULL DEFAULT '';
