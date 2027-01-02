package slm

import (
	"context"
	"database/sql"
	"errors"

	"kaliumstorage/internal/db"
)

// CleanupDestination queues deletion of verified replicas left by a removed mirror target.
func CleanupDestination(ctx context.Context, d *db.DB, policyID, storageID int64, prefix string) error {
	return d.InTx(ctx, func(tx *db.Tx) error {
		// Serialize with policy edits before checking membership.
		err := tx.QueryRow(ctx, `UPDATE slm_policies SET enabled=enabled WHERE id=? AND action='mirror' AND NOT deleting RETURNING id`, policyID).Scan(&policyID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPolicyNotFound
		}
		if err != nil {
			return err
		}
		var active, running bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_policy_destinations WHERE policy_id=? AND storage_id=? AND prefix=?),
 EXISTS(SELECT 1 FROM slm_jobs WHERE policy_id=? AND destination_id=? AND destination_prefix=? AND action='copy' AND state='running')`,
			policyID, storageID, prefix, policyID, storageID, prefix).Scan(&active, &running); err != nil {
			return err
		}
		if active {
			return errors.New("destination is still configured")
		}
		if running {
			return errors.New("destination has running copy jobs")
		}

		_, err = tx.Exec(ctx, `INSERT INTO slm_jobs(dedupe_key,generation_id,action,destination_id,policy_revision,state,next_run,object_key,policy_id,destination_prefix)
 SELECT 'slm-cleanup-' || MAX(j.id) || '-' || c.id,c.generation_id,'break',c.storage_id,0,'pending',0,c.object_key,j.policy_id,j.destination_prefix
 FROM slm_copies c JOIN slm_jobs j ON j.generation_id=c.generation_id AND j.destination_id=c.storage_id AND j.object_key=c.object_key
 WHERE j.policy_id=? AND j.action='copy' AND j.destination_id=? AND j.destination_prefix=? AND c.role='replica' AND c.state='verified'
 GROUP BY c.id,c.generation_id,c.storage_id,c.object_key,j.policy_id,j.destination_prefix
 ON CONFLICT(dedupe_key) DO UPDATE SET state='pending',next_run=0,attempts=0,finished_at=0 WHERE slm_jobs.state='failed'`, policyID, storageID, prefix)
		return err
	})
}

// Retained is one removed destination that still holds verified copies.
type Retained struct {
	StorageID     int64
	Prefix        string
	Copies, Bytes int64
}

// retainedCopies lists what CleanupDestination could delete for p: copies on destinations p no longer has.
// Copies with a queued delete are left out.
func retainedCopies(ctx context.Context, d *db.DB, p Policy) ([]Retained, error) {
	rows, err := d.Query(ctx, `SELECT k.destination_id, k.destination_prefix, COUNT(*), COALESCE(SUM(g.size),0)
 FROM (SELECT DISTINCT generation_id, destination_id, destination_prefix, object_key FROM slm_jobs WHERE policy_id=? AND action='copy') k
 JOIN slm_copies c ON c.generation_id=k.generation_id AND c.storage_id=k.destination_id AND c.object_key=k.object_key
 JOIN slm_generations g ON g.id=c.generation_id
 WHERE c.role='replica' AND c.state='verified' AND NOT EXISTS(SELECT 1 FROM slm_jobs b WHERE b.generation_id=c.generation_id
 AND b.destination_id=c.storage_id AND b.object_key=c.object_key AND b.action='break' AND b.state IN ('pending','running'))
 GROUP BY k.destination_id, k.destination_prefix ORDER BY k.destination_id, k.destination_prefix`, p.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	configured := map[fileKey]bool{}
	for _, t := range p.targets() {
		configured[fileKey{t.StorageID, t.Prefix}] = true
	}
	var out []Retained
	for rows.Next() {
		var r Retained
		if err := rows.Scan(&r.StorageID, &r.Prefix, &r.Copies, &r.Bytes); err != nil {
			return nil, err
		}
		if !configured[fileKey{r.StorageID, r.Prefix}] {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

// Call after locking the policy row and before inserting its destinations.
// Backfill can reuse the same generation and object key as an outstanding delete.
func checkDestinationCleanup(ctx context.Context, tx *db.Tx, policyID int64, target Destination) error {
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM slm_jobs WHERE policy_id=? AND destination_id=? AND destination_prefix=?
 AND action='break' AND state IN ('pending','running'))`, policyID, target.StorageID, target.Prefix).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return errors.New("destination cleanup is still in progress")
	}
	return nil
}
