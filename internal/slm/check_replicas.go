package slm

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"time"
)

// checkPageSize sets the stat pass: 1000 replicas a minute covers 14k replicas in about 15 minutes.
const checkPageSize = 1000

// Bound remote metadata requests independently of the source scan.
func (w Worker) checkReplicas(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	verify := time.NewTicker(cmp.Or(w.VerifyInterval, time.Minute))
	defer verify.Stop()
	var cursor, sampleCursor int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next, err := w.checkReplicaPage(ctx, cursor)
			if err != nil && ctx.Err() == nil {
				slog.Warn("mirror replica scan", "err", err)
			}
			cursor = next
		case <-verify.C:
			// A full read-back catches same-size corruption that a stat cannot see.
			var err error
			sampleCursor, err = w.sampleReplica(ctx, sampleCursor)
			if err != nil && ctx.Err() == nil {
				slog.Warn("mirror replica sample", "err", err)
			}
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
 AND p.approved_revision IS NOT NULL ORDER BY b.id LIMIT ?`, after, checkPageSize)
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
			if _, err := w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET state='quarantined' WHERE id=? AND object_key=? AND state='verified' AND verified_at=?", v.id, v.key, v.verified); err != nil {
				return after, err
			}
		}
	}
	return page[len(page)-1].id, nil
}

// sampleReplica reads one verified replica in full and quarantines it when its size or sha256 differ from the generation.
func (w Worker) sampleReplica(ctx context.Context, after int64) (int64, error) {
	var id, sid, size int64
	var key, want string
	err := w.Queue.DB.QueryRow(ctx, `SELECT b.id,b.storage_id,b.object_key,g.size,g.sha256
 FROM slm_copies b JOIN slm_generations g ON g.id=b.generation_id
 WHERE b.id>? AND b.state='verified' AND b.deleted_at=0 AND g.sha256<>''
 AND EXISTS(SELECT 1 FROM slm_jobs j JOIN slm_policies p ON p.id=j.policy_id JOIN slm_policy_destinations d ON d.policy_id=p.id AND d.storage_id=b.storage_id AND d.prefix=j.destination_prefix
  WHERE j.generation_id=b.generation_id AND j.destination_id=b.storage_id AND j.object_key=b.object_key AND j.action='copy'
  AND p.enabled AND p.action='mirror' AND p.approved_revision IS NOT NULL)
 ORDER BY b.id LIMIT 1`, after).Scan(&id, &sid, &key, &size, &want)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return after, err
	}
	backend, err := w.Files.Backend(ctx, sid)
	if err != nil {
		return id, nil
	}
	f, err := backend.Open(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return id, w.quarantine(ctx, id, sid, key, "missing")
	}
	if err != nil {
		return id, nil // transient: leave the copy verified and try again on a later pass
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	f.Close()
	if copyErr != nil {
		return id, nil
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != want {
		return id, w.quarantine(ctx, id, sid, key, "checksum mismatch")
	}
	return id, nil
}

func (w Worker) quarantine(ctx context.Context, id, sid int64, key, reason string) error {
	res, err := w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET state='quarantined' WHERE id=? AND object_key=? AND state='verified'", id, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	slog.Warn("mirror replica quarantined", "copy", id, "storage", sid, "object", key, "reason", reason, "rows", n)
	return nil
}
