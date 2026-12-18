-- Days a mirror keeps the copy of a file deleted on the source: -1 deletes at once, 0 keeps it for good.
ALTER TABLE slm_policies ADD COLUMN trash_days INTEGER NOT NULL DEFAULT 30;
-- When the source file was found deleted; 0 while it exists.
ALTER TABLE slm_copies ADD COLUMN deleted_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX filecache_etag ON filecache (etag);
CREATE INDEX slm_generations_etag ON slm_generations (source_etag);
