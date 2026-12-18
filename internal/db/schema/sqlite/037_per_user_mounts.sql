-- A mount of each user's own part of a storage: subpath holds {username}, which is filled in per user.
ALTER TABLE mounts ADD COLUMN subpath TEXT NOT NULL DEFAULT '';
