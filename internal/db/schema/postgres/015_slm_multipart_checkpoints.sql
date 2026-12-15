CREATE TABLE slm_job_uploads (
  job_id BIGINT PRIMARY KEY REFERENCES slm_jobs(id) ON DELETE CASCADE,
  upload_id TEXT NOT NULL,
  part_size BIGINT NOT NULL,
  created_at BIGINT NOT NULL
);

CREATE TABLE slm_job_parts (
  job_id BIGINT NOT NULL REFERENCES slm_jobs(id) ON DELETE CASCADE,
  part_number BIGINT NOT NULL,
  offset_bytes BIGINT NOT NULL,
  size BIGINT NOT NULL,
  etag TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  PRIMARY KEY (job_id, part_number)
);
