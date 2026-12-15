CREATE TABLE slm_jobs (
  id INTEGER PRIMARY KEY,
  dedupe_key TEXT NOT NULL UNIQUE,
  generation_id INTEGER NOT NULL REFERENCES slm_generations(id),
  action TEXT NOT NULL,
  destination_id INTEGER REFERENCES storages(id),
  policy_revision INTEGER NOT NULL,
  state TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_run INTEGER NOT NULL,
  lease_owner TEXT NOT NULL DEFAULT '',
  lease_until INTEGER NOT NULL DEFAULT 0,
  fence INTEGER NOT NULL DEFAULT 0,
  checkpoint TEXT NOT NULL DEFAULT '',
  last_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX slm_jobs_claim ON slm_jobs (state, next_run, id);
