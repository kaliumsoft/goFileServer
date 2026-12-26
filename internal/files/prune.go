package files

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"ncclone/internal/db"
)

var pruneBatch, pruneRounds = 500, 20

// droppedKeep leaves time to rescue the bytes of dropped versions by hand after a disk problem.
const droppedKeep = 30 * 24 * time.Hour

// Prune permanently removes expired history. Nonpositive ages disable that class of retention. One failing item does
// not stop the others; the errors are returned together (see pruneEach).
func (s *Service) Prune(ctx context.Context, versionAge, trashAge time.Duration) error {
	var errs []error
	if versionAge > 0 {
		errs = append(errs, s.pruneEach(ctx, s.expiredVersions(time.Now().Add(-versionAge).Unix())))
		errs = append(errs, s.pruneEach(ctx, s.expiredDropped(time.Now().Add(-max(versionAge, droppedKeep)).Unix())))
	}
	if trashAge > 0 {
		errs = append(errs, s.pruneEach(ctx, s.expiredTrash(time.Now().Add(-trashAge).Unix())))
	}
	return errors.Join(errs...)
}

// pruneItem is one expired thing and how to remove it.
type pruneItem struct {
	id     int64
	remove func() error
}

// pruneEach removes batches of items: load(after) returns up to pruneBatch items with id > after, in id order.
// A failing item does not stop the walk, so newer items are still reached. A round in which every item failed means
// the backend is down: stop there instead of waiting on a timeout per item. The error names the first 3 failures and
// counts the rest, so one bad hour is one short log line.
func (s *Service) pruneEach(ctx context.Context, load func(ctx context.Context, after int64) ([]pruneItem, error)) error {
	var errs []error
	failed := 0
	fail := func(err error) {
		if failed++; failed <= 3 {
			errs = append(errs, err)
		}
	}
	for round, last := 0, int64(0); round < pruneRounds && ctx.Err() == nil; round++ {
		batch, err := load(ctx, last)
		if err != nil {
			fail(err)
			break
		}
		roundFailed := 0
		for _, it := range batch {
			last = it.id
			if err := it.remove(); err != nil {
				roundFailed++
				fail(err)
			}
			if ctx.Err() != nil {
				break
			}
		}
		if len(batch) < pruneBatch || roundFailed == len(batch) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		fail(err)
	}
	if failed > 3 {
		errs = append(errs, fmt.Errorf("... and %d more failures", failed-3))
	}
	return errors.Join(errs...)
}

func (s *Service) expiredVersions(before int64) func(context.Context, int64) ([]pruneItem, error) {
	return func(ctx context.Context, after int64) ([]pruneItem, error) {
		rows, err := s.DB.Query(ctx, `SELECT id, file_id, storage_id, blob_path, size, mtime, checksum, created_at FROM versions WHERE created_at < ? AND id > ? AND `+onOpenStorage+` ORDER BY id LIMIT ?`, before, after, pruneBatch)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []pruneItem
		for rows.Next() {
			var v Version
			if err := rows.Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt); err != nil {
				return nil, err
			}
			out = append(out, pruneItem{v.ID, func() error {
				return s.underLock(ctx, v.StorageID, func() error { return s.removeVersion(ctx, v) })
			}})
		}
		return out, rows.Err()
	}
}

func (s *Service) expiredDropped(before int64) func(context.Context, int64) ([]pruneItem, error) {
	return func(ctx context.Context, after int64) ([]pruneItem, error) {
		rows, err := s.DB.Query(ctx, `SELECT id, storage_id, blob_path FROM dropped_versions WHERE dropped_at < ? AND id > ? AND `+onOpenStorage+` ORDER BY id LIMIT ?`, before, after, pruneBatch)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []pruneItem
		for rows.Next() {
			var id, sid int64
			var blob string
			if err := rows.Scan(&id, &sid, &blob); err != nil {
				return nil, err
			}
			out = append(out, pruneItem{id, func() error {
				return s.underLock(ctx, sid, func() error { return s.removeDropped(ctx, id, sid, blob) })
			}})
		}
		return out, rows.Err()
	}
}

func (s *Service) removeDropped(ctx context.Context, id, sid int64, blob string) error {
	// A file moved over another one takes over its blobs: those are in use and only the record goes.
	var used bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM versions WHERE storage_id = ? AND blob_path = ?)`, sid, blob).Scan(&used); err != nil {
		return err
	}
	if !used {
		be, err := s.Backend(ctx, sid)
		if err != nil {
			return err
		}
		if err := be.Remove(ctx, blob); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	_, err := s.DB.Exec(ctx, `DELETE FROM dropped_versions WHERE id = ?`, id)
	return err
}

func (s *Service) expiredTrash(before int64) func(context.Context, int64) ([]pruneItem, error) {
	return func(ctx context.Context, after int64) ([]pruneItem, error) {
		rows, err := s.DB.Query(ctx, `SELECT `+trashCols+` FROM trash WHERE deleted_at < ? AND id > ? AND `+onOpenStorage+` ORDER BY id LIMIT ?`, before, after, pruneBatch)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []pruneItem
		for rows.Next() {
			tp, err := scanTrash(rows)
			if err != nil {
				return nil, err
			}
			t := *tp
			out = append(out, pruneItem{t.ID, func() error {
				return s.underLock(ctx, t.StorageID, func() error { return s.PurgeTrash(ctx, t) })
			}})
		}
		return out, rows.Err()
	}
}

// underLock runs fn holding the storage's lock when the VFS has set one.
func (s *Service) PurgeTrash(ctx context.Context, t TrashEntry) error {
	be, err := s.Backend(ctx, t.StorageID)
	if err != nil {
		return err
	}
	if err := be.Remove(ctx, t.BlobPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	lo, hi := subtree(t.BlobPath)
	vr, err := s.DB.Query(ctx, `SELECT versions.id, versions.file_id, versions.storage_id, versions.blob_path, versions.size, versions.mtime, versions.checksum, versions.created_at
		FROM versions JOIN filecache ON versions.file_id = filecache.id WHERE filecache.storage_id = ? AND (filecache.path = ? OR (filecache.path >= ? AND filecache.path < ?))`, t.StorageID, t.BlobPath, lo, hi)
	if err != nil {
		return err
	}
	var versions []Version
	for vr.Next() {
		var v Version
		if err := vr.Scan(&v.ID, &v.FileID, &v.StorageID, &v.BlobPath, &v.Size, &v.MTime, &v.Checksum, &v.CreatedAt); err != nil {
			vr.Close()
			return err
		}
		versions = append(versions, v)
	}
	if err := vr.Err(); err != nil {
		vr.Close()
		return err
	}
	vr.Close()
	for _, v := range versions {
		if err := s.removeVersion(ctx, v); err != nil {
			return err
		}
	}
	if err := s.DB.InTx(ctx, func(tx *db.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM trash WHERE id = ?`, t.ID); err != nil {
			return err
		}
		return deleteTree(ctx, tx, t.StorageID, t.BlobPath)
	}); err != nil {
		return err
	}
	return nil
}
