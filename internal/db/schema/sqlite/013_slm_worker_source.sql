ALTER TABLE slm_generations ADD COLUMN source_storage_id INTEGER REFERENCES storages(id);
ALTER TABLE slm_generations ADD COLUMN source_path TEXT NOT NULL DEFAULT '';
ALTER TABLE slm_jobs ADD COLUMN object_key TEXT NOT NULL DEFAULT '';
