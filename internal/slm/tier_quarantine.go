package slm

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sync"
	"time"

	"ncclone/internal/db"
	"ncclone/internal/files"
	"ncclone/internal/logs"
	"ncclone/internal/storage"
)

var (
	errSourceUnavailable  = errors.New("source not available")
	errNotQuarantinedTier = errors.New("not a quarantined tier copy")
)

// restoreMu lets one tier restore run at a time: two of the same copy would share a staging object.
var restoreMu sync.Mutex

type tierCopy struct {
	sid, sourceSID, size  int64
	key, sourcePath, hash string
}

func (w Worker) quarantinedTier(ctx context.Context, id int64) (c tierCopy, err error) {
	err = w.Queue.DB.QueryRow(ctx, `SELECT c.storage_id, c.object_key, COALESCE(g.source_storage_id, 0), g.source_path, g.size, g.sha256
		FROM slm_copies c JOIN slm_generations g ON g.id=c.generation_id
		WHERE c.id=? AND c.role='tier' AND c.state='quarantined' AND c.deleted_at=0`, id).
		Scan(&c.sid, &c.key, &c.sourceSID, &c.sourcePath, &c.size, &c.hash)
	if errors.Is(err, sql.ErrNoRows) {
		err = errNotQuarantinedTier
	}
	return c, err
}

type tierPlace struct {
	sid  int64
	path string
}

// tierPlaces lists where the copy's files are, in storage order.
func (w Worker) tierPlaces(ctx context.Context, id int64) ([]tierPlace, error) {
	rows, err := w.Queue.DB.Query(ctx, `SELECT storage_id, path FROM slm_tiered WHERE copy_id=? ORDER BY storage_id, path`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tierPlace
	for rows.Next() {
		var p tierPlace
		if err := rows.Scan(&p.sid, &p.path); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// lockStorage holds one storage as ReleaseTiered does. Take it before moveMu.
func (w Worker) lockStorage(ctx context.Context, sid int64) (func(), error) {
	if w.Files.Lock == nil {
		return func() {}, nil
	}
	return w.Files.Lock(ctx, sid)
}

// RestoreTierCopy writes the object of a quarantined tier copy again, from a file that still has the recorded bytes.
// The copy is verified only after the new object was read back. Without such a file nothing changes.
func (w Worker) RestoreTierCopy(ctx context.Context, id int64) error {
	restoreMu.Lock()
	defer restoreMu.Unlock()
	c, err := w.quarantinedTier(ctx, id)
	if err != nil {
		return err
	}
	if c.hash == "" {
		return errors.New("no recorded sha256 to check a new copy against")
	}
	places, err := w.tierPlaces(ctx, id)
	if err != nil {
		return err
	}
	var src storage.Backend
	var from string
	for _, p := range append([]tierPlace{{c.sourceSID, c.sourcePath}}, places...) {
		b, err := w.Files.Backend(ctx, p.sid)
		if err != nil {
			continue
		}
		// Raw: the normal view would answer for a moved file with the tier copy itself.
		if verify(ctx, files.Raw(b), p.path, c.size, c.hash) == nil {
			src, from = files.Raw(b), p.path
			break
		}
	}
	if src == nil {
		return errSourceUnavailable
	}
	dst, err := w.Files.Backend(ctx, c.sid)
	if err != nil {
		return err
	}
	dst = files.Raw(dst)
	// The bad object stays until a checked one can take its place. SweepStaging removes a forgotten staging folder.
	staged := path.Join(storage.Internal, "tmp", fmt.Sprintf("tier-restore-%d", id), "new")
	if _, err := copyVerified(ctx, src, from, dst, staged, c.size, c.hash, time.Now()); err != nil {
		return err
	}
	defer func() {
		if err := dst.Remove(context.WithoutCancel(ctx), path.Dir(staged)); err != nil {
			slog.WarnContext(ctx, "tier restore staging folder left", append(logs.Actor(ctx), "storage", c.sid, "path", path.Dir(staged), "err", err)...)
		}
	}()
	unlock, err := w.lockStorage(ctx, c.sourceSID)
	if err != nil {
		return err
	}
	defer unlock()
	moveMu.Lock()
	defer moveMu.Unlock()
	// The copy may have been moved, discarded or found good while the bytes were copied.
	if c, err = w.quarantinedTier(ctx, id); err != nil {
		return err
	}
	if err := mkdirParents(ctx, dst, c.key); err != nil {
		return err
	}
	if err := dst.Rename(ctx, staged, c.key); err != nil && !errors.Is(err, storage.ErrSourceLeft) {
		return err
	}
	if err := verify(ctx, dst, c.key, c.size, c.hash); err != nil {
		return err
	}
	now := time.Now().Unix()
	return w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := files.LockTiered(ctx, tx); err != nil {
			return err
		}
		res, err := tx.Exec(ctx, `UPDATE slm_copies SET state='verified', quarantine_reason='', verified_at=?, checked_at=?
			WHERE id=? AND object_key=? AND role='tier' AND state='quarantined'`, now, now, id, c.key)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, errNotQuarantinedTier)
		}
		return nil
	})
}

// DiscardTierCopy drops a quarantined tier copy: its rows in slm_tiered and its object. A file without bytes on its
// source is lost with it. An object that cannot be removed now is left to the tier sweep.
func (w Worker) DiscardTierCopy(ctx context.Context, id int64) error {
	c, err := w.quarantinedTier(ctx, id)
	if err != nil {
		return err
	}
	places, err := w.tierPlaces(ctx, id)
	if err != nil {
		return err
	}
	var held int64
	for _, p := range places { // in storage order, each once
		if p.sid == held {
			continue
		}
		unlock, err := w.lockStorage(ctx, p.sid)
		if err != nil {
			return err
		}
		defer unlock()
		held = p.sid
	}
	moveMu.Lock()
	defer moveMu.Unlock()
	if err := w.Queue.DB.InTx(ctx, func(tx *db.Tx) error {
		if err := files.LockTiered(ctx, tx); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `UPDATE slm_copies SET state='deleting', deleted_at=?
			WHERE id=? AND role='tier' AND state='quarantined' AND deleted_at=0 RETURNING storage_id, object_key`, time.Now().Unix(), id).Scan(&c.sid, &c.key)
		if errors.Is(err, sql.ErrNoRows) {
			return errNotQuarantinedTier
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM slm_tiered WHERE copy_id=?`, id)
		return err
	}); err != nil {
		return err
	}
	slog.InfoContext(ctx, "quarantined tier copy discarded", append(logs.Actor(ctx), "copy", id, "storage", c.sid, "object", c.key)...)
	if err := w.dropTierObject(context.WithoutCancel(ctx), id, c.sid, c.key); err != nil {
		slog.WarnContext(ctx, "discarded tier object not removed yet", append(logs.Actor(ctx), "storage", c.sid, "object", c.key, "err", err)...)
	}
	return nil
}
