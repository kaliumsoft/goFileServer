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

	"kaliumstorage/internal/storage"
)

// checkReplicas runs the background mirror check every CheckInterval. Each verified replica is read back in full
// at most once in the time that recheck gives for its storage. Files opened through vfs are checked on their own (see openVerifiedReplica).
func (w Worker) checkReplicas(ctx context.Context) {
	ticker := time.NewTicker(cmp.Or(w.CheckInterval, time.Hour))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := w.checkDue(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("mirror replica check", "err", err)
			}
		}
	}
}

// checkPassLimit caps the read-backs of one pass, so a big mirror is spread over several hours instead of one burst.
// A variable for tests.
// shortcut: copies that cannot be read stay first in line, so 2000 of them on an unreachable mirror stop the check of
// the others; skip that storage if it happens.
var checkPassLimit = 2000

// dueReplica selects the replicas that are checked at all; due adds the condition on the last check.
const dueReplica = ` FROM slm_copies b JOIN slm_generations g ON g.id=b.generation_id
 WHERE b.state='verified' AND b.deleted_at=0 AND g.sha256<>''
 AND EXISTS(SELECT 1 FROM slm_jobs j JOIN slm_policies p ON p.id=j.policy_id JOIN slm_policy_destinations d ON d.policy_id=p.id AND d.storage_id=b.storage_id AND d.prefix=j.destination_prefix
  WHERE j.generation_id=b.generation_id AND j.destination_id=b.storage_id AND j.object_key=b.object_key AND j.action='copy'
  AND p.enabled AND p.action='mirror' AND p.approved_revision IS NOT NULL)`

// recheck returns the least time between two read-backs on a storage of this kind; negative means never. Reading back
// from an object store costs traffic, so by default it happens once a year there.
func (w Worker) recheck(kind string) time.Duration {
	def := 365 * 24 * time.Hour
	if kind == "local" {
		def = 24 * time.Hour
	}
	return cmp.Or(w.RecheckAfter[kind], w.RecheckAfter[""], def)
}

// due returns dueReplica narrowed to the copies last checked long enough ago for the kind of their storage, and its
// arguments.
func (w Worker) due(now time.Time) (query string, args []any) {
	before := func(kind string) int64 {
		d := w.recheck(kind)
		if d < 0 {
			return 0 // never: no check time is below it
		}
		return now.Add(-d).Unix()
	}
	query = dueReplica + " AND b.checked_at<(SELECT CASE s.kind"
	for _, kind := range storage.Kinds() {
		query += " WHEN '" + kind + "' THEN CAST(? AS BIGINT)"
		args = append(args, before(kind))
	}
	return query + " ELSE CAST(? AS BIGINT) END FROM storages s WHERE s.id=b.storage_id)", append(args, before(""))
}

// dueReplicas returns up to checkPassLimit due copies, the longest unchecked first, so that none is starved.
func (w Worker) dueReplicas(ctx context.Context) ([]int64, error) {
	query, args := w.due(time.Now())
	rows, err := w.Queue.DB.Query(ctx, "SELECT b.id"+query+" ORDER BY b.checked_at, b.id LIMIT ?", append(args, checkPassLimit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// checkDue reads back up to checkPassLimit due replicas, then queues repairs for the bad ones and warns about files
// left with no good copy.
func (w Worker) checkDue(ctx context.Context) error {
	ids, err := w.dueReplicas(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if err := w.sampleReplica(ctx, id); err != nil {
			return err
		}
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
		slog.Warn("mirror files with no good copy", "files", n)
	}
	return err
}

// sampleReplica reads the replica id in full, if it is still due, and quarantines it when its size or sha256 differ
// from the generation. A checked replica is marked with the time, so it is not due again until the time of recheck has passed.
func (w Worker) sampleReplica(ctx context.Context, id int64) error {
	now := time.Now()
	var sid, size int64
	var key, want string
	query, args := w.due(now)
	err := w.Queue.DB.QueryRow(ctx, "SELECT b.storage_id,b.object_key,g.size,g.sha256"+query+" AND b.id=?", append(args, id)...).Scan(&sid, &key, &size, &want)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	backend, err := w.Files.Backend(ctx, sid)
	if err != nil {
		return nil
	}
	f, err := backend.Open(ctx, key)
	if errors.Is(err, fs.ErrNotExist) {
		return w.quarantine(ctx, id, sid, key, "missing")
	}
	if err != nil {
		slog.Warn("mirror replica read failed, retry next pass", "copy", id, "storage", sid, "object", key, "err", err)
		return nil // transient: not marked, so the next pass tries it again
	}
	h := sha256.New()
	n, copyErr := io.Copy(h, f)
	f.Close()
	if copyErr != nil {
		slog.Warn("mirror replica read failed, retry next pass", "copy", id, "storage", sid, "object", key, "err", copyErr)
		return nil
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != want {
		return w.quarantine(ctx, id, sid, key, "checksum mismatch")
	}
	_, err = w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET checked_at=? WHERE id=?", now.Unix(), id)
	return err
}

func (w Worker) quarantine(ctx context.Context, id, sid int64, key, reason string) error {
	res, err := w.Queue.DB.Exec(ctx, "UPDATE slm_copies SET state='quarantined', quarantine_reason=?, checked_at=? WHERE id=? AND object_key=? AND state='verified'", reason, time.Now().Unix(), id, key)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	slog.Warn("mirror replica quarantined", "copy", id, "storage", sid, "object", key, "reason", reason, "rows", n)
	return nil
}
