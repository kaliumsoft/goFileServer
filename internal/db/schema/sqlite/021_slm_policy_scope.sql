ALTER TABLE slm_policies ADD COLUMN source_scope TEXT NOT NULL DEFAULT 'any';
ALTER TABLE slm_policies ADD COLUMN destination_storage_id INTEGER REFERENCES storages(id);
