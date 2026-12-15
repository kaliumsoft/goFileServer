CREATE TABLE slm_policies (
  id INTEGER PRIMARY KEY,
  revision INTEGER NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  priority INTEGER NOT NULL,
  storage_id INTEGER REFERENCES storages(id),
  path_prefix TEXT NOT NULL DEFAULT '',
  glob TEXT NOT NULL DEFAULT '',
  exclude_json TEXT NOT NULL DEFAULT '[]',
  size_gte INTEGER NOT NULL DEFAULT 0,
  action TEXT NOT NULL
);

CREATE TABLE slm_plans (
  id INTEGER PRIMARY KEY,
  policy_id INTEGER NOT NULL REFERENCES slm_policies(id),
  policy_revision INTEGER NOT NULL,
  scope_digest TEXT NOT NULL,
  summary TEXT NOT NULL,
  approved_by INTEGER,
  approved_at INTEGER
);
