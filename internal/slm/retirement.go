package slm

import (
	"context"
	"database/sql"
	"fmt"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// RetireVerifiedGeneration removes source bytes only after an approved persisted plan
// and a verified replica cover the exact generation.
func RetireVerifiedGeneration(ctx context.Context, d *db.DB, fs *files.Service, planID, generationID int64) error {
	var approved sql.NullInt64
	if err := d.QueryRow(ctx, `SELECT approved_at FROM slm_plans WHERE id = ?`, planID).Scan(&approved); err != nil {
		return err
	}
	if !approved.Valid {
		return fmt.Errorf("retirement plan is not approved")
	}
	var sourceID int64
	var sourcePath string
	var copies int
	if err := d.QueryRow(ctx, `SELECT source_storage_id, source_path FROM slm_generations WHERE id = ?`, generationID).Scan(&sourceID, &sourcePath); err != nil {
		return err
	}
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies WHERE generation_id = ? AND state = 'verified'`, generationID).Scan(&copies); err != nil {
		return err
	}
	if copies == 0 {
		return fmt.Errorf("generation %d has no verified replica", generationID)
	}
	b, err := fs.Backend(ctx, sourceID)
	if err != nil {
		return err
	}
	if err := b.Remove(ctx, sourcePath); err != nil {
		return err
	}
	_, err = d.Exec(ctx, `UPDATE slm_generations SET state = 'retired' WHERE id = ? AND state <> 'retired'`, generationID)
	return err
}
