-- filecache.path is COLLATE "C". A join against a column in another collation cannot use the source index,
-- so every file in a mirror scan sequentially read slm_generations.
ALTER TABLE slm_generations ALTER COLUMN source_path TYPE TEXT COLLATE "C";
-- id in the index answers "newest generation of this file" (MAX(id)) without walking the primary key.
DROP INDEX IF EXISTS slm_generations_source;
CREATE INDEX slm_generations_source ON slm_generations (source_storage_id, source_path, id);
