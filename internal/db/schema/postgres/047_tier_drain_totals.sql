-- Early deployments of migration 042 lacked the drain progress totals.
ALTER TABLE slm_tier_drains
  ADD COLUMN IF NOT EXISTS total_objects BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS total_bytes BIGINT NOT NULL DEFAULT 0;
