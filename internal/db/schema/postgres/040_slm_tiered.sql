-- Files whose bytes were moved to a tier storage. A file on disk at the same path wins over its row.
-- released is FALSE until the source file has been deleted. Several rows (versions, copies) can share one object.
CREATE TABLE slm_tiered (
  storage_id BIGINT NOT NULL REFERENCES storages(id),
  path TEXT COLLATE "C" NOT NULL,
  dir TEXT COLLATE "C" NOT NULL,
  copy_id BIGINT NOT NULL REFERENCES slm_copies(id),
  size BIGINT NOT NULL,
  mtime BIGINT NOT NULL,
  released BOOLEAN NOT NULL DEFAULT FALSE,
  PRIMARY KEY (storage_id, path)
);
CREATE INDEX slm_tiered_dir ON slm_tiered (storage_id, dir);
CREATE INDEX slm_tiered_copy ON slm_tiered (copy_id);
-- Last read or write of a file (unix seconds) on that day.
ALTER TABLE slm_access_buckets ADD COLUMN last_at BIGINT NOT NULL DEFAULT 0;
-- When the worker began to watch access for this tier policy. Nothing counts as idle before it.
ALTER TABLE slm_policies ADD COLUMN tier_since BIGINT NOT NULL DEFAULT 0;
