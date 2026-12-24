-- Version blobs whose file left the index: kept a while for rescue by hand, then pruned.
CREATE TABLE IF NOT EXISTS dropped_versions (
  id INTEGER PRIMARY KEY,
  storage_id INTEGER NOT NULL REFERENCES storages(id),
  blob_path TEXT NOT NULL,
  path TEXT NOT NULL,
  dropped_at INTEGER NOT NULL
);
-- Prune asks for each dropped blob whether a version still uses it.
CREATE INDEX IF NOT EXISTS versions_blob ON versions (blob_path);
