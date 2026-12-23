CREATE TABLE slm_tier_drains (
  id INTEGER PRIMARY KEY,
  policy_id INTEGER NOT NULL REFERENCES slm_policies(id),
  source_storage_id INTEGER NOT NULL REFERENCES storages(id),
  target_storage_id INTEGER NOT NULL DEFAULT 0,
  target_prefix TEXT NOT NULL DEFAULT '',
  policy_revision INTEGER NOT NULL,
  cursor_copy_id INTEGER NOT NULL DEFAULT 0,
  moved_objects INTEGER NOT NULL DEFAULT 0,
  moved_bytes INTEGER NOT NULL DEFAULT 0,
  total_objects INTEGER NOT NULL DEFAULT 0,
  total_bytes INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL DEFAULT 'running' CHECK (state IN ('running','blocked','done')),
  last_error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX slm_tier_drains_state ON slm_tier_drains (state, id);
