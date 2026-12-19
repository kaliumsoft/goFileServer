-- Last read-back of a replica (unix seconds). The background check skips a replica checked within RecheckAfter.
ALTER TABLE slm_copies ADD COLUMN checked_at INTEGER NOT NULL DEFAULT 0;
