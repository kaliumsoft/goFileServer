CREATE TABLE slm_manifest_events (
  id INTEGER PRIMARY KEY,
  generation_id INTEGER NOT NULL REFERENCES slm_generations(id),
  revision INTEGER NOT NULL,
  payload TEXT NOT NULL,
  published_at INTEGER NOT NULL,
  UNIQUE (generation_id, revision)
);
CREATE INDEX slm_manifest_events_pending ON slm_manifest_events (id, published_at);
