CREATE TABLE slm_pins (
  storage_id INTEGER NOT NULL REFERENCES storages(id),
  path TEXT NOT NULL,
  actor_id INTEGER,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (storage_id, path)
);
