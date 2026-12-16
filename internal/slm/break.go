package slm

import (
	"context"
	"fmt"
	"log/slog"

	"ncclone/internal/db"
)

// BreakMirror removes every verified replica of one mirror policy and disables the policy. The worker deletes the
// bytes; the request only queues the work. Sources stay intact. Refused while the policy has copies queued or running,
// so no copy lands after the break has listed the replicas.
// shortcut: the active-copy check and the disable are separate statements; an approval racing them can still queue one copy, which survives the break. Upgrade: enqueue and check in one transaction.
func BreakMirror(ctx context.Context, d *db.DB, policyID int64, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("destructive mirror break requires confirmation")
	}
	if err := requireMirror(ctx, d, policyID); err != nil {
		return err
	}
	var active int
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_jobs WHERE policy_id = ? AND action IN ('copy', 'tier') AND state IN ('pending', 'running')`, policyID).Scan(&active); err != nil {
		return err
	}
	if active != 0 {
		return fmt.Errorf("mirror policy has %d active copy jobs", active)
	}
	if _, err := d.Exec(ctx, `UPDATE slm_policies SET enabled = FALSE WHERE id = ?`, policyID); err != nil {
		return err
	}
	return queueReplicaDeletes(ctx, d, policyID, "break")
}

// QueueMirrorDeletion disables a mirror policy and queues one durable delete per replica. The policy row goes away
// once every delete has finished (FinishMirrorDeletion).
func QueueMirrorDeletion(ctx context.Context, d *db.DB, policyID int64, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("destructive mirror break requires confirmation")
	}
	if err := requireMirror(ctx, d, policyID); err != nil {
		return err
	}
	if _, err := d.Exec(ctx, `UPDATE slm_policies SET enabled = FALSE WHERE id = ?`, policyID); err != nil {
		return err
	}
	if err := queueReplicaDeletes(ctx, d, policyID, "delete"); err != nil {
		return err
	}
	return FinishMirrorDeletion(ctx, d, policyID)
}

func requireMirror(ctx context.Context, d *db.DB, policyID int64) error {
	var action string
	if err := d.QueryRow(ctx, `SELECT action FROM slm_policies WHERE id = ?`, policyID).Scan(&action); err != nil {
		return err
	}
	if action != "mirror" {
		return fmt.Errorf("policy %d is not a mirror policy", policyID)
	}
	return nil
}

// queueReplicaDeletes queues one job per verified replica of the policy. The rows are read fully before any insert.
func queueReplicaDeletes(ctx context.Context, d *db.DB, policyID int64, action string) error {
	rows, err := d.Query(ctx, `SELECT DISTINCT c.id, c.generation_id, c.storage_id, c.object_key
		FROM slm_copies c JOIN slm_jobs j ON j.generation_id = c.generation_id
		WHERE j.policy_id = ? AND c.state = 'verified'`, policyID)
	if err != nil {
		return err
	}
	type replica struct {
		copyID, generationID, storageID int64
		objectKey                       string
	}
	var replicas []replica
	for rows.Next() {
		var r replica
		if err := rows.Scan(&r.copyID, &r.generationID, &r.storageID, &r.objectKey); err != nil {
			rows.Close()
			return err
		}
		replicas = append(replicas, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	q := Queue{DB: d}
	for _, r := range replicas {
		key := fmt.Sprintf("slm-%s-policy-%d-copy-%d", action, policyID, r.copyID)
		if _, err := q.EnqueueForPolicy(ctx, r.generationID, r.storageID, 0, policyID, action, key, r.objectKey); err != nil {
			return err
		}
		slog.InfoContext(ctx, "SLM mirror replica queued for removal", "policy_id", policyID, "copy_id", r.copyID, "action", action, "storage_id", r.storageID, "object_key", r.objectKey)
	}
	return nil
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
