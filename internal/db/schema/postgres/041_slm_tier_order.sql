ALTER TABLE slm_policy_destinations ADD COLUMN idle_days BIGINT NOT NULL DEFAULT 14;
INSERT INTO slm_policy_destinations (policy_id,storage_id,prefix,priority,role,idle_days)
SELECT id,destination_storage_id,destination_prefix,1,'required',COALESCE(NULLIF(grace_days,0),14) FROM slm_policies
WHERE action='tier' AND destination_storage_id IS NOT NULL ON CONFLICT (policy_id,storage_id) DO NOTHING;
ALTER TABLE slm_tiered ADD COLUMN entered_at BIGINT NOT NULL DEFAULT 0;
UPDATE slm_tiered SET entered_at = CAST(EXTRACT(EPOCH FROM NOW()) AS BIGINT) WHERE entered_at = 0;
