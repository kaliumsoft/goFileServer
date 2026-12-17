package slm

import (
	"context"
	"database/sql"
	"fmt"
	"time"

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
	var policyID int64
	if err := d.QueryRow(ctx, `SELECT policy_id FROM slm_plans WHERE id = ?`, planID).Scan(&policyID); err != nil {
		return err
	}
	policy, err := LoadPolicy(ctx, d, policyID)
	if err != nil {
		return err
	}
	graceDays := policy.GraceDays
	if graceDays <= 0 {
		graceDays = 14
	}
	var sourceID, createdAt int64
	var sourcePath string
	var copies int
	if err := d.QueryRow(ctx, `SELECT source_storage_id, source_path, created_at FROM slm_generations WHERE id = ?`, generationID).Scan(&sourceID, &sourcePath, &createdAt); err != nil {
		return err
	}
	anchor := time.Unix(createdAt, 0)
	var fileID int64
	var lastAccess sql.NullString
	if err := d.QueryRow(ctx, `SELECT id FROM filecache WHERE storage_id = ? AND path = ? AND is_dir = FALSE`, sourceID, sourcePath).Scan(&fileID); err == nil {
		if err := d.QueryRow(ctx, `SELECT MAX(day) FROM slm_access_buckets WHERE file_id = ?`, fileID).Scan(&lastAccess); err != nil {
			return err
		}
	}
	if lastAccess.Valid && lastAccess.String != "" {
		accessed, err := time.Parse("2006-01-02", lastAccess.String)
		if err != nil {
			return fmt.Errorf("parse last access for generation %d: %w", generationID, err)
		}
		anchor = accessed
	} else {
		graceDays = 31
	}
	if !graceExpired(time.Now().UTC(), anchor, graceDays) {
		return fmt.Errorf("generation %d is within its %d-day retirement grace period", generationID, graceDays)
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

func graceExpired(now, anchor time.Time, days int) bool {
	return days > 0 && !now.Before(anchor.Add(time.Duration(float64(days)*24*float64(time.Hour)/slmTimeScale())))
}

// timeScale makes one policy day count as 1/timeScale real days (test VMs). Set once at startup by SetTimeScale.
var timeScale = 1.0

// SetTimeScale sets the policy time scale from config slm.time_scale; values below 1 keep real time.
func SetTimeScale(scale float64) {
	if scale >= 1 {
		timeScale = scale
	}
}

func slmTimeScale() float64 { return timeScale }
