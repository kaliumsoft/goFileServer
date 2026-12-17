-- Same index as PostgreSQL, so both dialects keep the same version numbers.
DROP INDEX IF EXISTS slm_generations_source;
CREATE INDEX slm_generations_source ON slm_generations (source_storage_id, source_path, id);
