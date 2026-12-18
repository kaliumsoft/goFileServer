-- The source file of a generation: a mirror copy follows it by ID, so a rename after an edit is still a rename.
ALTER TABLE slm_generations ADD COLUMN source_file_id INTEGER NOT NULL DEFAULT 0;
UPDATE slm_generations SET source_file_id = COALESCE((SELECT MIN(f.id) FROM filecache f WHERE f.etag = slm_generations.source_etag), 0) WHERE source_etag <> '';
CREATE INDEX slm_generations_file ON slm_generations (source_file_id);
-- SQLite can give a deleted file's ID to a new file.
CREATE TRIGGER slm_source_file_gone AFTER DELETE ON filecache BEGIN UPDATE slm_generations SET source_file_id = 0 WHERE source_file_id = OLD.id; END;
