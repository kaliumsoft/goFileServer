CREATE TABLE IF NOT EXISTS slm_job_error_ack (
  job_id BIGINT PRIMARY KEY REFERENCES slm_jobs(id) ON DELETE CASCADE,
  fingerprint TEXT NOT NULL
);
