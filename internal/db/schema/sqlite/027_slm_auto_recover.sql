ALTER TABLE slm_policies ADD COLUMN auto_recover BOOLEAN NOT NULL DEFAULT FALSE;
CREATE TABLE slm_recovery_events (
  id INTEGER PRIMARY KEY,
  policy_id INTEGER NOT NULL,
  generation_id INTEGER NOT NULL,
  copy_id INTEGER NOT NULL,
  storage_id INTEGER NOT NULL,
  path TEXT NOT NULL,
  size INTEGER NOT NULL,
  sha256 TEXT NOT NULL,
  recovered_at INTEGER NOT NULL
);
