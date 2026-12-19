CREATE INDEX IF NOT EXISTS slm_copies_gen_dest ON slm_copies (generation_id, storage_id, object_key, state);
