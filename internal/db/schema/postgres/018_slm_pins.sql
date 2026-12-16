CREATE TABLE slm_pins (
  storage_id BIGINT NOT NULL REFERENCES storages(id),
  path TEXT NOT NULL,
  actor_id BIGINT,
  created_at BIGINT NOT NULL,
  PRIMARY KEY (storage_id, path)
);
