-- Why a replica was quarantined (missing, checksum mismatch), shown on the admin quarantine tab.
ALTER TABLE slm_copies ADD COLUMN quarantine_reason TEXT NOT NULL DEFAULT '';
