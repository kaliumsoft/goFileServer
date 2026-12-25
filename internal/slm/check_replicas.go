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

	"ncclone/internal/logs"
)

// checkReplicas runs the background mirror check every CheckInterval. Each verified replica is read back in full
// at most once per RecheckAfter. Files opened through vfs are checked on their own (see openVerifiedReplica).
func (w Worker) checkReplicas(ctx context.Context) {
	ticker := time.NewTicker(cmp.Or(w.CheckInterval, time.Hour))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.checkDue(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "mirror replica check", "err", err)
			}
		}
	}
}

// checkPassLimit caps the read-backs of one pass, so a big mirror is spread over several hours instead of one burst.
const checkPassLimit = 2000

// checkDue reads back up to checkPassLimit due replicas in id order, then queues repairs for the bad ones and warns
// about files left with no good copy.
func (w Worker) checkDue(ctx context.Context) error {
	var cursor int64
	for n := 0; ctx.Err() == nil && n < checkPassLimit; n++ {
		next, err := w.sampleReplica(ctx, cursor)
		if err != nil {
			return err
		}
		if next == 0 {
			break
		}
		cursor = next
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := w.Queue.RepairQuarantined(ctx); err != nil {
		return err
	}
	return w.warnNoGoodCopy(ctx)
}

// warnNoGoodCopy logs a warning for each file that has replicas, but none verified.
func (w Worker) warnNoGoodCopy(ctx context.Context) error {
	var n int
	err := w.Queue.DB.QueryRow(ctx, `SELECT COUNT(*) FROM slm_generations g
		WHERE EXISTS(SELECT 1 FROM slm_copies c WHERE c.generation_id=g.id AND c.role='replica' AND c.deleted_at=0)
		AND NOT EXISTS(SELECT 1 FROM slm_copies c WHERE c.generation_id=g.id AND c.role='replica' AND c.deleted_at=0 AND c.state='verified')`).Scan(&n)
	if err == nil && n > 0 {
		slog.WarnContext(ctx, "mirror files with no good copy", "files", n)
	}
	return err
}

// sampleReplica reads one due replica in full and quarantines it when its size or sha256 differ from the generation.
// A quarantined tier copy has no repair, so it is read again and serves files once it is good.
// A checked replica is marked with the time, so it is not due again until RecheckAfter has passed.
func (w Worker) sampleReplica(ctx context.Context, after int64) (int64, error) {
	now := time.Now()
	due := now.Add(-cmp.Or(w.RecheckAfter, 24*time.Hour)).Unix()
	var id, sid, size int64
	var key, want string
	err := w.Queue.DB.QueryRow(ctx, `SELECT b.id,b.storage_id,b.object_key,g.size,g.sha256
 FROM slm_copies b JOIN slm_generations g ON g.id=b.generation_id
 WHERE b.id>? AND b.checked_at<? AND b.deleted_at=0 AND g.sha256<>''
 AND (b.role='tier' AND b.state IN ('verified','quarantined') OR b.state='verified' AND EXISTS(SELECT 1 FROM slm_jobs j JOIN slm_policies p ON p.id=j.policy_id JOIN slm_policy_destinations d ON d.policy_id=p.id AND d.storage_id=b.storage_id AND d.prefix=j.destination_prefix
  WHERE j.generation_id=b.generation_id AND j.destination_id=b.storage_id AND j.object_key=b.object_key AND j.action='copy'
  AND p.enabled AND p.action='mirror' AND p.approved_revision IS NOT NULL))
 ORDER BY b.id LIMIT 1`, after, due).Scan(&id, &sid, &key, &size, &want)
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
		slog.WarnContext(ctx, "mirror replica read failed, retry next pass", "copy", id, "storage", sid, "object", key, "err", err)
		return id, nil // transient: not marked, so the next pass tries it again
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	f.Close()
	if copyErr != nil {
		slog.WarnContext(ctx, "mirror replica read failed, retry next pass", "copy", id, "storage", sid, "object", key, "err", copyErr)
		return id, nil
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != want {
		return id, w.quarantine(ctx, id, sid, key, "checksum mismatch")
	}
	_, err = w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET checked_at=?, state='verified', quarantine_reason='' WHERE id=?", now.Unix(), id)
	return id, err
}

// quarantine takes a bad copy out of use. A tier copy that is still bad only gets its check time.
// A tier copy that was good until now is restored once from its source, if that still has the bytes.
func (w Worker) quarantine(ctx context.Context, id, sid int64, key, reason string) error {
	var newTier bool
	if err := w.Queue.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM slm_copies WHERE id=? AND role='tier' AND state='verified')", id).Scan(&newTier); err != nil {
		return err
	}
	res, err := w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET state='quarantined', quarantine_reason=?, checked_at=? WHERE id=? AND object_key=? AND state IN ('verified','quarantined')", reason, time.Now().Unix(), id, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	slog.WarnContext(ctx, "mirror replica quarantined", "copy", id, "storage", sid, "object", key, "reason", reason, "rows", n)
	if newTier && n == 1 {
		// A failure is not the check's: the copy stays listed for the admin.
		if err := w.RestoreTierCopy(ctx, id); err != nil {
			slog.WarnContext(ctx, "quarantined tier copy not restored", append(logs.Actor(ctx), "copy", id, "storage", sid, "object", key, "err", err)...)
		} else {
			slog.InfoContext(ctx, "quarantined tier copy restored from its source", append(logs.Actor(ctx), "copy", id, "storage", sid, "object", key)...)
		}
	}
	return nil
}
