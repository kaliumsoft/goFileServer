package slm

import (
	"context"
	"time"

	"ncclone/internal/db"
)

// QuarantinedCopy is a replica that failed its check and waits for an admin decision.
type QuarantinedCopy struct {
	ID         int64
	StorageID  int64
	ObjectKey  string
	SourceSID  int64
	SourcePath string
	Reason     string
	CheckedAt  time.Time
	Good       int // verified copies the file still has
	Tier       bool
}

// ListQuarantined returns quarantined replicas, files with no good copy first.
func ListQuarantined(ctx context.Context, d *db.DB) ([]QuarantinedCopy, error) {
	rows, err := d.Query(ctx, `SELECT c.id, c.storage_id, c.object_key, g.source_storage_id, g.source_path, c.quarantine_reason, c.checked_at,
		(SELECT COUNT(*) FROM slm_copies o WHERE o.generation_id=c.generation_id AND o.state='verified' AND o.deleted_at=0), c.role='tier'
		FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.state='quarantined' AND c.deleted_at=0 AND c.role IN ('replica','tier')
		ORDER BY 8, c.id LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuarantinedCopy
	for rows.Next() {
		var c QuarantinedCopy
		var checked int64
		if err := rows.Scan(&c.ID, &c.StorageID, &c.ObjectKey, &c.SourceSID, &c.SourcePath, &c.Reason, &checked, &c.Good, &c.Tier); err != nil {
			return nil, err
		}
		c.CheckedAt = time.Unix(checked, 0)
		out = append(out, c)
	}
	return out, rows.Err()
}

// DiscardCopy takes a quarantined replica out of the mirror count. Its bytes stay on the storage; nothing is deleted.
// A tier copy stays listed: it can be the only copy of its file.
func DiscardCopy(ctx context.Context, d *db.DB, id int64) error {
	_, err := d.Exec(ctx, `UPDATE slm_copies SET state='discarded' WHERE id=? AND state='quarantined' AND role='replica'`, id)
	return err
}
