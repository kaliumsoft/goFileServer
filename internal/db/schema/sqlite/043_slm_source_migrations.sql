CREATE TABLE slm_source_migrations (
  id INTEGER PRIMARY KEY,
  policy_id INTEGER NOT NULL REFERENCES slm_policies(id),
  source_storage_id INTEGER NOT NULL REFERENCES storages(id),
  target_storage_id INTEGER NOT NULL REFERENCES storages(id),
  policy_revision INTEGER NOT NULL,
  source_kind TEXT NOT NULL,
  source_config TEXT NOT NULL,
  replacement_kind TEXT NOT NULL,
  replacement_config TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'running' CHECK (state IN ('running','ready','blocked','done')),
  copied_objects INTEGER NOT NULL DEFAULT 0,
  copied_bytes INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX slm_source_migrations_state ON slm_source_migrations (state, id);
