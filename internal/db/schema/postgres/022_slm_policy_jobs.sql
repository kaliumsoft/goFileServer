ALTER TABLE slm_jobs ADD COLUMN policy_id BIGINT REFERENCES slm_policies(id);
