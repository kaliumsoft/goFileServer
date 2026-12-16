package slm

import (
	"context"
	"fmt"
	"ncclone/internal/db"
	"ncclone/internal/files"
)

// CleanupOrphans removes replicas and jobs that no longer belong to a policy.
func CleanupOrphans(ctx context.Context, d *db.DB, fs *files.Service) (int, error) {
	rows, err := d.Query(ctx, `SELECT DISTINCT c.id, c.storage_id, c.object_key
		FROM slm_copies c JOIN slm_jobs j ON j.generation_id = c.generation_id
		LEFT JOIN slm_policies p ON p.id = j.policy_id WHERE p.id IS NULL`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	deleted := 0
	for rows.Next() {
		var id, storageID int64
		var objectKey string
		if err := rows.Scan(&id, &storageID, &objectKey); err != nil {
			return deleted, err
		}
		b, err := fs.Backend(ctx, storageID)
		if err != nil {
			return deleted, err
		}
		if err := b.Remove(ctx, objectKey); err != nil {
			return deleted, fmt.Errorf("remove orphan replica %d: %w", id, err)
		}
		if _, err := d.Exec(ctx, `DELETE FROM slm_copies WHERE id = ?`, id); err != nil {
			return deleted, err
		}
		deleted++
	}
	if err := rows.Err(); err != nil {
		return deleted, err
	}
	if _, err := d.Exec(ctx, `DELETE FROM slm_jobs WHERE policy_id IS NULL`); err != nil {
		return deleted, err
	}
	_, err = d.Exec(ctx, `DELETE FROM slm_generations
		WHERE id NOT IN (SELECT generation_id FROM slm_copies)
		AND id NOT IN (SELECT generation_id FROM slm_refs WHERE generation_id IS NOT NULL)
		AND id NOT IN (SELECT generation_id FROM slm_manifest_events)`)
	return deleted, err
}
