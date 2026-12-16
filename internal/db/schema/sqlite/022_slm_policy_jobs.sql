ALTER TABLE slm_jobs ADD COLUMN policy_id INTEGER REFERENCES slm_policies(id);
