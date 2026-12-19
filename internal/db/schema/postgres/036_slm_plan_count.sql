-- The number of decisions, so the jobs list does not read every plan's summary (megabytes each).
ALTER TABLE slm_plans ADD COLUMN decision_count INTEGER NOT NULL DEFAULT 0;
UPDATE slm_plans SET decision_count = CASE WHEN summary LIKE '[%' THEN json_array_length(summary::json) ELSE 0 END;
