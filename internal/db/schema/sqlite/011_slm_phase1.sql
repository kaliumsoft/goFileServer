CREATE TABLE slm_generations (
  id INTEGER PRIMARY KEY,
  size INTEGER NOT NULL,
  sha256 TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  state TEXT NOT NULL,
  manifest_revision INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE slm_refs (
  kind TEXT NOT NULL,
  entry_id INTEGER NOT NULL,
  relative_path TEXT NOT NULL,
  generation_id INTEGER REFERENCES slm_generations(id),
  observed_since INTEGER NOT NULL,
  accessed_at INTEGER NOT NULL,
  PRIMARY KEY (kind, entry_id, relative_path)
);
CREATE INDEX slm_refs_generation ON slm_refs (generation_id);
CREATE INDEX slm_refs_accessed ON slm_refs (accessed_at, entry_id);

CREATE TABLE slm_copies (
  id INTEGER PRIMARY KEY,
  generation_id INTEGER NOT NULL REFERENCES slm_generations(id),
  storage_id INTEGER NOT NULL REFERENCES storages(id),
  object_key TEXT NOT NULL,
  object_version TEXT NOT NULL,
  role TEXT NOT NULL,
  state TEXT NOT NULL,
  verified_at INTEGER,
  method TEXT NOT NULL DEFAULT '',
  retire_after INTEGER,
  UNIQUE (storage_id, object_key, object_version)
);
CREATE INDEX slm_copies_generation ON slm_copies (generation_id);
CREATE INDEX slm_copies_storage_state ON slm_copies (storage_id, state, id);

CREATE TABLE slm_access_buckets (
  file_id INTEGER NOT NULL REFERENCES filecache(id) ON DELETE CASCADE,
  day TEXT NOT NULL,
  reads INTEGER NOT NULL,
  PRIMARY KEY (file_id, day)
);
