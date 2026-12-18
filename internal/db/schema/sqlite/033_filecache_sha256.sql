-- SHA-256 of the bytes this server wrote; empty when unknown (external or copied files).
ALTER TABLE filecache ADD COLUMN sha256 TEXT NOT NULL DEFAULT '';
