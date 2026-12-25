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

// QuarantinePage is one page of the quarantine list. From and To number its rows within Total, from 1; both are 0
// when the list is empty.
type QuarantinePage struct {
	Rows               []QuarantinedCopy
	Total, Page, Pages int
	Size, From, To     int
}

const quarantinePageSize, quarantinePageMax = 50, 200

// ListQuarantined returns one page of quarantined replica and tier copies, files with no good copy first. A size
// below 1 means 50 and one above 200 means 200. A page past the end gives the last one.
func ListQuarantined(ctx context.Context, d *db.DB, page, size int) (QuarantinePage, error) {
	if size < 1 {
		size = quarantinePageSize
	}
	p := QuarantinePage{Size: min(size, quarantinePageMax)}
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.state='quarantined' AND c.deleted_at=0 AND c.role IN ('replica','tier')`).Scan(&p.Total); err != nil {
		return p, err
	}
	p.Pages = max(1, (p.Total+p.Size-1)/p.Size)
	p.Page = min(max(page, 1), p.Pages)
	offset := (p.Page - 1) * p.Size
	rows, err := d.Query(ctx, `SELECT c.id, c.storage_id, c.object_key, g.source_storage_id, g.source_path, c.quarantine_reason, c.checked_at,
		(SELECT COUNT(*) FROM slm_copies o WHERE o.generation_id=c.generation_id AND o.state='verified' AND o.deleted_at=0), c.role='tier'
		FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.state='quarantined' AND c.deleted_at=0 AND c.role IN ('replica','tier')
		ORDER BY 8, c.id LIMIT ? OFFSET ?`, p.Size, offset)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		var c QuarantinedCopy
		var checked int64
		if err := rows.Scan(&c.ID, &c.StorageID, &c.ObjectKey, &c.SourceSID, &c.SourcePath, &c.Reason, &checked, &c.Good, &c.Tier); err != nil {
			return p, err
		}
		c.CheckedAt = time.Unix(checked, 0)
		p.Rows = append(p.Rows, c)
	}
	if len(p.Rows) > 0 {
		p.From, p.To = offset+1, offset+len(p.Rows)
	}
	return p, rows.Err()
}

// DiscardCopy takes a quarantined replica out of the mirror count. Its bytes stay on the storage; nothing is deleted.
// A tier copy stays listed: it can be the only copy of its file.
func DiscardCopy(ctx context.Context, d *db.DB, id int64) error {
	_, err := d.Exec(ctx, `UPDATE slm_copies SET state='discarded' WHERE id=? AND state='quarantined' AND role='replica'`, id)
	return err
}
