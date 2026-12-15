CREATE TABLE slm_job_uploads (
  job_id INTEGER PRIMARY KEY REFERENCES slm_jobs(id) ON DELETE CASCADE,
  upload_id TEXT NOT NULL,
  part_size INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);

CREATE TABLE slm_job_parts (
  job_id INTEGER NOT NULL REFERENCES slm_jobs(id) ON DELETE CASCADE,
  part_number INTEGER NOT NULL,
  offset_bytes INTEGER NOT NULL,
  size INTEGER NOT NULL,
  etag TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  PRIMARY KEY (job_id, part_number)
);
