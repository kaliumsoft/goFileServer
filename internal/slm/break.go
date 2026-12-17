package slm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"ncclone/internal/db"
)

// BreakMirror removes every verified replica of one mirror policy and disables the policy. The worker deletes the
// bytes; the request only queues the work. Sources stay intact. Refused while the policy has copies queued or running,
// so no copy lands after the break has listed the replicas.
func BreakMirror(ctx context.Context, d *db.DB, policyID int64, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("destructive mirror break requires confirmation")
	}
	return d.InTx(ctx, func(tx *db.Tx) error {
		if err := requireUnprotected(ctx, tx, policyID); err != nil {
			return err
		}
		if err := disableMirror(ctx, tx, policyID, false); err != nil {
			return err
		}
		var active int
		if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM slm_jobs WHERE policy_id=? AND state IN ('pending','running')", policyID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return fmt.Errorf("mirror policy has %d active copy jobs", active)
		}
		return queueReplicaDeletes(ctx, tx, policyID, "break")
	})
}

// QueueMirrorDeletion disables a mirror policy and queues one durable delete per replica. The policy row goes away
// once every delete has finished (FinishMirrorDeletion).
func QueueMirrorDeletion(ctx context.Context, d *db.DB, policyID int64, confirmed bool) error {
	if !confirmed {
		return fmt.Errorf("destructive mirror break requires confirmation")
	}
	return d.InTx(ctx, func(tx *db.Tx) error {
		if err := requireUnprotected(ctx, tx, policyID); err != nil {
			return err
		}
		if err := disableMirror(ctx, tx, policyID, true); err != nil {
			return err
		}
		return finishDeletion(ctx, tx, policyID)
	})
}

// requireUnprotected refuses to break or delete a mirror policy that still has more than one destination or requires
// more than one copy. The admin lowers minimum copies to 1, removes the extra destinations and saves first.
func requireUnprotected(ctx context.Context, tx *db.Tx, id int64) error {
	var action string
	var minimum, destinations int64
	if err := tx.QueryRow(ctx, `SELECT p.action, p.minimum_copies, (SELECT COUNT(*) FROM slm_policy_destinations d WHERE d.policy_id = p.id)
		FROM slm_policies p WHERE p.id=?`, id).Scan(&action, &minimum, &destinations); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPolicyNotFound
		}
		return err
	}
	if action == "mirror" && (minimum > 1 || destinations > 1) {
		return fmt.Errorf("mirror policy has %d destinations and minimum copies %d: set minimum copies to 1 and keep one destination, save, then break or delete it", destinations, minimum)
	}
	return nil
}

func disableMirror(ctx context.Context, tx *db.Tx, id int64, deleting bool) error {
	return tx.QueryRow(ctx, `UPDATE slm_policies SET enabled=FALSE,approved_revision=NULL,deleting=? WHERE id=? AND action='mirror' AND NOT deleting RETURNING id`, deleting, id).Scan(&id)
}

// queueReplicaDeletes queues one job per verified replica of the policy. The rows are read fully before any insert.
func queueReplicaDeletes(ctx context.Context, tx *db.Tx, id int64, action string) error {
	_, err := tx.Exec(ctx, `INSERT INTO slm_jobs(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id)
 SELECT DISTINCT 'slm-' || CAST(? AS TEXT) || '-copy-' || c.id,c.generation_id,?,c.storage_id,0,'pending',0,c.object_key,j.policy_id
 FROM slm_copies c JOIN slm_jobs j ON j.generation_id=c.generation_id AND j.destination_id=c.storage_id AND j.object_key=c.object_key
 WHERE j.policy_id=? AND j.action='copy' AND c.role='replica' AND c.state='verified'
 ON CONFLICT(dedupe_key) DO NOTHING`, action, action, id)
	return err
}

func FinishMirrorDeletion(ctx context.Context, d *db.DB, id int64) error {
	return d.InTx(ctx, func(tx *db.Tx) error { return finishDeletion(ctx, tx, id) })
}

func finishDeletion(ctx context.Context, tx *db.Tx, id int64) error {
	err := tx.QueryRow(ctx, `UPDATE slm_policies SET enabled=FALSE WHERE id=? AND deleting RETURNING id`, id).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_jobs WHERE policy_id=? AND state IN ('pending','running'))`, id).Scan(&active); err != nil || active {
		return err
	}
	if err := queueReplicaDeletes(ctx, tx, id, "delete"); err != nil {
		return err
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_jobs WHERE policy_id=? AND action='delete' AND state<>'done')`, id).Scan(&active); err != nil || active {
		return err
	}
	if _, err := tx.Exec(ctx, "DELETE FROM slm_plans WHERE policy_id=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE slm_jobs SET policy_id=NULL WHERE policy_id=?", id); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "DELETE FROM slm_policies WHERE id=?", id)
	return err
}

func resumeDeletions(ctx context.Context, d *db.DB) error {
	rows, err := d.Query(ctx, `SELECT id FROM slm_policies p WHERE deleting AND NOT EXISTS(SELECT 1 FROM slm_jobs WHERE policy_id=p.id AND state IN ('pending','running'))`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := FinishMirrorDeletion(ctx, d, id); err != nil {
			return err
		}
	}
	return nil
}
