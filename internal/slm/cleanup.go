package slm

import (
	"context"

	"kaliumstorage/internal/db"
)

// CleanupOrphans prunes finished jobs that no policy owns and generations nothing refers to.
// Replica bytes are never touched: a deleted mirror policy keeps its backups on purpose.
func CleanupOrphans(ctx context.Context, d *db.DB) (int64, error) {
	res, err := d.Exec(ctx, `DELETE FROM slm_jobs WHERE policy_id IS NULL AND state IN (?, ?)`, StateDone, StateFailed)
	if err != nil {
		return 0, err
	}
	pruned, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	_, err = d.Exec(ctx, `DELETE FROM slm_generations
		WHERE id NOT IN (SELECT generation_id FROM slm_copies)
		AND id NOT IN (SELECT generation_id FROM slm_refs WHERE generation_id IS NOT NULL)
		AND id NOT IN (SELECT generation_id FROM slm_manifest_events)
		AND id NOT IN (SELECT generation_id FROM slm_jobs)`)
	return pruned, err
}
