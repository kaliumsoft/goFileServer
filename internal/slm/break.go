package slm

import (
	"context"
	"fmt"
	"log/slog"

	"ncclone/internal/db"
	"ncclone/internal/files"
)

// BreakMirror removes only replicas created by one mirror policy. Sources stay intact.
func BreakMirror(ctx context.Context, d *db.DB, fs *files.Service, policyID int64, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("destructive mirror break requires confirmation")
	}
	var action string
	if err := d.QueryRow(ctx, `SELECT action FROM slm_policies WHERE id = ?`, policyID).Scan(&action); err != nil {
		return err
	}
	if action != "mirror" {
		return fmt.Errorf("policy %d is not a mirror policy", policyID)
	}
	var active int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs WHERE policy_id = ? AND state IN ('pending', 'running')`, policyID).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return fmt.Errorf("mirror policy has %d active jobs", active)
	}
	rows, err := d.Query(ctx, `SELECT c.id, c.storage_id, c.object_key, c.generation_id
		FROM slm_copies c JOIN slm_jobs j ON j.generation_id = c.generation_id
		WHERE j.policy_id = ?`, policyID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var copyID, storageID, generationID int64
		var objectKey string
		if err := rows.Scan(&copyID, &storageID, &objectKey, &generationID); err != nil {
			return err
		}
		b, err := fs.Backend(ctx, storageID)
		if err != nil {
			return err
		}
		if err := b.Remove(ctx, objectKey); err != nil {
			return fmt.Errorf("remove replica %d: %w", copyID, err)
		}
		if _, err := d.Exec(ctx, `DELETE FROM slm_copies WHERE id = ?`, copyID); err != nil {
			return err
		}
		slog.InfoContext(ctx, "SLM mirror replica deleted", "policy_id", policyID, "copy_id", copyID, "generation_id", generationID, "storage_id", storageID, "object_key", objectKey)
	}
	return rows.Err()
}

// QueueMirrorDeletion disables a mirror policy and queues one durable delete per replica.
func QueueMirrorDeletion(ctx context.Context, d *db.DB, policyID int64, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("destructive mirror break requires confirmation")
	}
	var action string
	if err := d.QueryRow(ctx, `SELECT action FROM slm_policies WHERE id = ?`, policyID).Scan(&action); err != nil {
		return err
	}
	if action != "mirror" {
		return fmt.Errorf("policy %d is not a mirror policy", policyID)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_policies SET enabled = FALSE WHERE id = ?`, policyID); err != nil {
		return err
	}
	rows, err := d.Query(ctx, `SELECT c.generation_id, c.storage_id, c.object_key, c.id
		FROM slm_copies c JOIN slm_jobs j ON j.generation_id = c.generation_id
		WHERE j.policy_id = ? AND c.state = 'verified'`, policyID)
	if err != nil {
		return err
	}
	defer rows.Close()
	q := Queue{DB: d}
	for rows.Next() {
		var generationID, storageID, copyID int64
		var objectKey string
		if err := rows.Scan(&generationID, &storageID, &objectKey, &copyID); err != nil {
			return err
		}
		if _, err := q.EnqueueForPolicy(ctx, generationID, storageID, 0, policyID, "delete",
			fmt.Sprintf("slm-delete-policy-%d-copy-%d", policyID, copyID), objectKey); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	return FinishMirrorDeletion(ctx, d, policyID)
}

func FinishMirrorDeletion(ctx context.Context, d *db.DB, policyID int64) error {
	var active int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs WHERE policy_id = ? AND action = 'delete' AND state IN ('pending', 'running')`, policyID).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return nil
	}
	_, err := d.Exec(ctx, `DELETE FROM slm_plans WHERE policy_id = ?`, policyID)
	if err != nil {
		return err
	}
	_, err = d.Exec(ctx, `UPDATE slm_jobs SET policy_id = NULL WHERE policy_id = ?`, policyID)
	if err != nil {
		return err
	}
	_, err = d.Exec(ctx, `DELETE FROM slm_policies WHERE id = ?`, policyID)
	return err
}
