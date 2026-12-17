CREATE TABLE slm_policy_destinations (
  policy_id BIGINT NOT NULL REFERENCES slm_policies(id) ON DELETE CASCADE,
  storage_id BIGINT NOT NULL REFERENCES storages(id),
  prefix TEXT NOT NULL DEFAULT '',
  priority INTEGER NOT NULL CHECK (priority > 0),
  role TEXT NOT NULL CHECK (role IN ('required','secondary','optional')),
  PRIMARY KEY (policy_id,storage_id),
  UNIQUE (policy_id,priority)
);
INSERT INTO slm_policy_destinations (policy_id,storage_id,prefix,priority,role)
SELECT id,destination_storage_id,destination_prefix,1,'required' FROM slm_policies
WHERE action='mirror' AND destination_storage_id IS NOT NULL;
UPDATE slm_policies SET minimum_copies=1 WHERE action='mirror';
