package slm

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"time"
)

// Bound remote metadata requests independently of the source scan.
func (w Worker) checkReplicas(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	var cursor int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next, err := w.checkReplicaPage(ctx, cursor)
			if err != nil {
				slog.Warn("mirror replica scan", "err", err)
			}
			cursor = next
		}
	}
}

func (w Worker) checkReplicaPage(ctx context.Context, after int64) (int64, error) {
	rows, err := w.Queue.DB.Query(ctx, `SELECT DISTINCT b.id,b.storage_id,b.object_key,g.size,b.verified_at
 FROM slm_copies b JOIN slm_generations g ON g.id=b.generation_id
 JOIN filecache f ON f.storage_id=g.source_storage_id AND f.path=g.source_path AND f.etag=g.source_etag
 JOIN slm_jobs j ON j.generation_id=g.id AND j.destination_id=b.storage_id AND j.object_key=b.object_key
 JOIN slm_policy_destinations d ON d.policy_id=j.policy_id AND d.storage_id=b.storage_id AND d.prefix=j.destination_prefix
 JOIN slm_policies p ON p.id=j.policy_id
 WHERE b.id>? AND b.state='verified' AND j.action='copy' AND p.enabled AND p.action='mirror'
 AND p.revision=p.approved_revision ORDER BY b.id LIMIT 64`, after)
	if err != nil {
		return after, err
	}
	defer rows.Close()
	type item struct {
		id, sid, size, verified int64
		key                     string
	}
	var page []item
	for rows.Next() {
		var v item
		if err := rows.Scan(&v.id, &v.sid, &v.key, &v.size, &v.verified); err != nil {
			return after, err
		}
		page = append(page, v)
	}
	if err := rows.Err(); err != nil {
		return after, err
	}
	if len(page) == 0 {
		return 0, nil
	}
	for _, v := range page {
		if ctx.Err() != nil {
			return after, ctx.Err()
		}
		backend, err := w.Files.Backend(ctx, v.sid)
		if err != nil {
			continue
		}
		info, err := backend.Stat(ctx, v.key)
		if errors.Is(err, fs.ErrNotExist) || err == nil && (info.IsDir || info.Size != v.size) {
			if _, err := w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET state='quarantined' WHERE id=? AND state='verified' AND verified_at=?", v.id, v.verified); err != nil {
				return after, err
			}
		}
	}
	return page[len(page)-1].id, nil
}
